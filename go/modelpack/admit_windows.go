package modelpack

import (
	"fmt"
	"os"

	"github.com/openabstractions/abstraction-identity/fileid"
	"golang.org/x/sys/windows"
)

// openPinned opens path for reading with other writers and deleters
// refused while the handle is open, so the bytes Admit hashes are the
// bytes it parses and decodes.
func openPinned(path string) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

// fileIdentity names the file f holds open: its volume serial number, its
// file ID and its last-write time. A replaced file has another ID, and a
// file written in place another write time.
func fileIdentity(f *os.File) (string, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return "", err
	}
	return fmt.Sprintf("%08x:%08x%08x:%08x%08x", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow,
		info.LastWriteTime.HighDateTime, info.LastWriteTime.LowDateTime), nil
}

// localVolume refuses a package file that is not on a local drive: its
// path as named, and the final path of the handle f, through any link or
// junction on the way (fileid.LocalPath). Another machine can write a file
// on a network share whatever this handle refuses.
func localVolume(f *os.File, path string) error {
	if err := fileid.LocalPath(path); err != nil {
		return err
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetFinalPathNameByHandle(windows.Handle(f.Fd()), &buf[0], uint32(len(buf)), 0 /* VOLUME_NAME_DOS */)
	if err != nil {
		return &os.PathError{Op: "final path", Path: path, Err: err}
	}
	if int(n) >= len(buf) {
		return fmt.Errorf("the final path of %s is too long", path)
	}
	return fileid.LocalPath(windows.UTF16ToString(buf[:n]))
}

// freeSpace refuses a volume holding dir with fewer than n bytes free to
// this account.
func freeSpace(dir string, n int64) error {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	var free, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, &total, &totalFree); err != nil {
		return &os.PathError{Op: "free space", Path: dir, Err: err}
	}
	if free < uint64(n) {
		return fmt.Errorf("%s has %d bytes free, %d are needed", dir, free, n)
	}
	return nil
}

// moveNoReplace renames from to to and fails when a file stands at to.
func moveNoReplace(from, to string) error {
	f, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	t, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	if err := windows.MoveFileEx(f, t, 0); err != nil {
		return &os.LinkError{Op: "move", Old: from, New: to, Err: err}
	}
	return nil
}
