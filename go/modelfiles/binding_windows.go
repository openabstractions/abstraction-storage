//go:build windows

package modelfiles

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/openabstractions/abstraction-identity/fileid"
)

// fsctlQueryUSNJournal is CTL_CODE(FILE_DEVICE_FILE_SYSTEM, 61,
// METHOD_BUFFERED, FILE_ANY_ACCESS).
const fsctlQueryUSNJournal = 0x000900f4

// fileIDInfo is FILE_ID_INFO: the volume serial and the 128-bit file ID.
type fileIDInfo struct {
	VolumeSerialNumber uint64
	FileID             [16]byte
}

// FileBinding answers the identity of the open file h as one string: its
// volume serial, 128-bit file ID, size and last-write time, and, on a file
// system that keeps a change journal, its USN and the journal's ID. A file
// changed while nobody held it reads another binding: a write changes its
// USN, and a journal made anew changes the journal's ID. Without a journal
// the binding is volume, file ID, size and last-write time.
func FileBinding(h uintptr) (string, error) {
	binding, _, err := FileBindingJournal(h)
	return binding, err
}

// FileBindingJournal is FileBinding, answering beside it why the binding
// holds no USN when its file system's change journal did not read: the
// control call's error, with its code. journal is nil when the binding
// carries the USN.
func FileBindingJournal(h uintptr) (binding string, journal error, err error) {
	fh := windows.Handle(h)
	var id fileIDInfo
	if err := windows.GetFileInformationByHandleEx(fh, windows.FileIdInfo, (*byte)(unsafe.Pointer(&id)), uint32(unsafe.Sizeof(id))); err != nil {
		return "", nil, fmt.Errorf("modelfiles: the file's ID: %w", err)
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(fh, &info); err != nil {
		return "", nil, fmt.Errorf("modelfiles: the file's size and time: %w", err)
	}
	size := int64(info.FileSizeHigh)<<32 | int64(info.FileSizeLow)
	written := int64(info.LastWriteTime.HighDateTime)<<32 | int64(info.LastWriteTime.LowDateTime)
	binding = fmt.Sprintf("windows:%016x:%s:%d:%d", id.VolumeSerialNumber, hex.EncodeToString(id.FileID[:]), size, written)
	usn, id8, err := fileUSN(fh)
	if err != nil {
		return binding, err, nil
	}
	return fmt.Sprintf("%s:usn:%d:%016x", binding, usn, id8), nil, nil
}

// fileUSN answers the file's USN and its volume's journal ID, and whether
// the file system keeps a journal for it.
func fileUSN(h windows.Handle) (usn, journal uint64, err error) {
	usn, err = fileid.FileUSN(h)
	if err != nil {
		return 0, 0, fmt.Errorf("modelfiles: %w", err)
	}
	var n uint32
	var data [80]byte
	if err := windows.DeviceIoControl(h, fsctlQueryUSNJournal, nil, 0, &data[0], uint32(len(data)), &n, nil); err != nil {
		return 0, 0, fmt.Errorf("modelfiles: the volume's change journal (code %d): %w", errCode(err), err)
	}
	if n < 8 {
		return 0, 0, fmt.Errorf("modelfiles: the change journal's record holds %d bytes", n)
	}
	return usn, binary.LittleEndian.Uint64(data[:8]), nil
}

// errCode is a Windows error's number, 0 for another error.
func errCode(err error) uint32 {
	var errno windows.Errno
	if errors.As(err, &errno) {
		return uint32(errno)
	}
	return 0
}
