//go:build windows

package layout

import (
	"errors"
	"log"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

// forceReplaceClearing sends Replace down the path for Windows before 10 1809
// and file systems without FILE_RENAME_INFORMATION_EX. Tests set it.
var forceReplaceClearing bool

// Replace renames from over to, an existing read-only file, and leaves the
// read-only mark on the replaced file's other names. FILE_ATTRIBUTE_READONLY
// belongs to the file, so clearing it on to before an ordinary rename would
// clear it on every hard link to the replaced file as well.
//
// The rename goes through one handle of from with FileRenameInfoEx and
// FILE_RENAME_IGNORE_READONLY_ATTRIBUTE (Windows 10 1809). Where the system or
// file system refuses that class or flag, Replace clears the replaced file's
// mark, renames, and sets the mark back on the file through its file ID, so
// its remaining names keep it. A failed rename leaves the replaced file under
// the name with its mark.
func Replace(from, to string) error {
	if !forceReplaceClearing {
		err := replaceIgnoringReadOnly(from, to)
		if !unlinkUnsupported(err) {
			return replaceError(from, to, err)
		}
	}
	return replaceError(from, to, replaceClearing(from, to))
}

func replaceIgnoringReadOnly(from, to string) error {
	source, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	target, err := windows.UTF16FromString(to)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(source, windows.DELETE|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	// FILE_RENAME_INFO with Flags in place of ReplaceIfExists: Flags,
	// RootDirectory, FileNameLength, then the name without its terminator.
	type renameInfo struct {
		Flags          uint32
		RootDirectory  windows.Handle
		FileNameLength uint32
		FileName       [1]uint16
	}
	nameBytes := (len(target) - 1) * 2
	size := int(unsafe.Offsetof(renameInfo{}.FileName)) + nameBytes + 2
	buffer := make([]byte, size)
	info := (*renameInfo)(unsafe.Pointer(&buffer[0]))
	info.Flags = windows.FILE_RENAME_REPLACE_IF_EXISTS | windows.FILE_RENAME_POSIX_SEMANTICS | windows.FILE_RENAME_IGNORE_READONLY_ATTRIBUTE
	info.FileNameLength = uint32(nameBytes)
	copy(unsafe.Slice(&info.FileName[0], len(target)), target)
	return windows.SetFileInformationByHandle(h, windows.FileRenameInfoEx, &buffer[0], uint32(size))
}

func replaceClearing(from, to string) error {
	name, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return os.Rename(from, to)
		}
		return err
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		windows.CloseHandle(h)
		return err
	}
	sealed := info.FileAttributes
	if sealed&windows.FILE_ATTRIBUTE_READONLY == 0 {
		windows.CloseHandle(h)
		return os.Rename(from, to)
	}
	err = unlinkSetAttributes(h, sealed&^windows.FILE_ATTRIBUTE_READONLY)
	// An ordinary rename refuses to replace a file that has an open handle,
	// so the handle closes before it.
	windows.CloseHandle(h)
	if err != nil {
		return err
	}
	renamed := os.Rename(from, to)
	if renamed != nil {
		// The replaced file still holds the name; its mark goes back on.
		return errors.Join(renamed, setAttributesByName(to, sealed))
	}
	// The replaced file is reached by its file ID to put the mark back on
	// its remaining names. A file with no names left is gone, and nothing
	// carries the mark.
	return remarkByID(filepath.Dir(to), uint64(info.FileIndexHigh)<<32|uint64(info.FileIndexLow), sealed)
}

func setAttributesByName(path string, attributes uint32) error {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	return windows.SetFileAttributes(name, attributes)
}

var procOpenFileByID = windows.NewLazySystemDLL("kernel32.dll").NewProc("OpenFileById")

func remarkByID(dir string, id uint64, attributes uint32) error {
	name, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	volume, err := windows.CreateFile(name, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(volume)
	// FILE_ID_DESCRIPTOR: size, type FileIdType, then the id in a 16-byte union.
	descriptor := struct {
		size, kind uint32
		id         uint64
		_          uint64
	}{size: 24, id: id}
	r, _, callErr := procOpenFileByID.Call(uintptr(volume), uintptr(unsafe.Pointer(&descriptor)),
		uintptr(windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES),
		uintptr(windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE), 0,
		uintptr(windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS))
	h := windows.Handle(r)
	if h == windows.InvalidHandle {
		if errors.Is(callErr, windows.ERROR_INVALID_PARAMETER) || errors.Is(callErr, windows.ERROR_FILE_NOT_FOUND) {
			// No name is left.
			return nil
		}
		if errors.Is(callErr, windows.ERROR_ACCESS_DENIED) {
			// The file is being deleted, or its other names cannot be
			// reached; the replacement stands either way.
			log.Printf("layout: replaced %s; the read-only mark could not go back on the old file's other names: %v", dir, callErr)
			return nil
		}
		return callErr
	}
	defer windows.CloseHandle(h)
	return unlinkSetAttributes(h, attributes)
}

func replaceError(from, to string, err error) error {
	if err == nil {
		return nil
	}
	return &os.LinkError{Op: "replace", Old: from, New: to, Err: err}
}
