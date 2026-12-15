//go:build windows

package layout

import (
	"errors"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// forceClearing sends Unlink down the path for Windows before 10 1809 and
// file systems without FILE_DISPOSITION_INFORMATION_EX. Tests set it.
var forceClearing bool

// Unlink removes the name path and leaves the read-only mark storage puts on
// a committed blob (STORAGE-BLOB-READONLY) on the file and its other names.
// FILE_ATTRIBUTE_READONLY belongs to the file,
// so every other hard link to it keeps the mark. os.Remove clears the mark to
// delete a read-only name and leaves it cleared for the remaining links.
//
// The delete goes through one handle with FileDispositionInfoEx and
// FILE_DISPOSITION_FLAG_IGNORE_READONLY_ATTRIBUTE (Windows 10 1809). Where the
// system or file system refuses that class or flag, Unlink clears the mark
// under the same handle, marks the name for deletion and sets the mark back
// before the handle closes and the name goes.
func Unlink(path string) error {
	return unlink(path, nil)
}

// UnlinkSame is Unlink for the file held open as held: it removes path only
// while the name still leads to that file, and the delete goes through the
// handle whose identity was compared, so a file put under the name meanwhile
// stays. A name that leads elsewhere is ErrChanged.
func UnlinkSame(path string, held *os.File) error {
	return unlink(path, held)
}

func unlink(path string, held *os.File) error {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return &os.PathError{Op: "unlink", Path: path, Err: err}
	}
	h, err := windows.CreateFile(name, windows.DELETE|windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return &os.PathError{Op: "unlink", Path: path, Err: err}
	}
	defer windows.CloseHandle(h)
	if held != nil {
		same, err := sameFile(h, windows.Handle(held.Fd()))
		if err != nil {
			return &os.PathError{Op: "unlink", Path: path, Err: err}
		}
		if !same {
			return &os.PathError{Op: "unlink", Path: path, Err: ErrChanged}
		}
	}
	if !forceClearing {
		flags := uint32(windows.FILE_DISPOSITION_DELETE | windows.FILE_DISPOSITION_POSIX_SEMANTICS |
			windows.FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE)
		err = windows.SetFileInformationByHandle(h, windows.FileDispositionInfoEx, (*byte)(unsafe.Pointer(&flags)), uint32(unsafe.Sizeof(flags)))
		if !unlinkUnsupported(err) {
			return unlinkError(path, err)
		}
	}
	return unlinkError(path, unlinkClearing(h))
}

// unlinkUnsupported reports a disposition class or flag this Windows version or
// file system does not know.
func unlinkUnsupported(err error) bool {
	return errors.Is(err, windows.ERROR_INVALID_PARAMETER) || errors.Is(err, windows.ERROR_NOT_SUPPORTED) ||
		errors.Is(err, windows.ERROR_INVALID_FUNCTION)
}

func unlinkClearing(h windows.Handle) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return err
	}
	sealed := info.FileAttributes
	if sealed&windows.FILE_ATTRIBUTE_READONLY == 0 {
		return unlinkDispose(h, true)
	}
	if err := unlinkSetAttributes(h, sealed&^windows.FILE_ATTRIBUTE_READONLY); err != nil {
		return err
	}
	err := unlinkDispose(h, true)
	// A name marked for deletion goes when this handle closes. The mark goes
	// back first; a mark that cannot go back keeps the name.
	if restore := unlinkSetAttributes(h, sealed); restore != nil {
		if err == nil {
			err = unlinkDispose(h, false)
		}
		return errors.Join(restore, err)
	}
	return err
}

func unlinkDispose(h windows.Handle, remove bool) error {
	flag := byte(0)
	if remove {
		flag = 1
	}
	return windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, &flag, 1)
}

// unlinkSetAttributes changes only the attributes of an open file. Zero times leave
// every timestamp as it is.
func unlinkSetAttributes(h windows.Handle, attributes uint32) error {
	if attributes == 0 {
		attributes = windows.FILE_ATTRIBUTE_NORMAL
	}
	var basic struct {
		creation, access, write, change int64
		attributes                      uint32
		_                               uint32
	}
	basic.attributes = attributes
	return windows.SetFileInformationByHandle(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic)))
}

func unlinkError(path string, err error) error {
	if err == nil {
		return nil
	}
	return &os.PathError{Op: "unlink", Path: path, Err: err}
}

func sameFile(a, b windows.Handle) (bool, error) {
	var first, second windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(a, &first); err != nil {
		return false, err
	}
	if err := windows.GetFileInformationByHandle(b, &second); err != nil {
		return false, err
	}
	return first.VolumeSerialNumber == second.VolumeSerialNumber && first.FileIndexHigh == second.FileIndexHigh &&
		first.FileIndexLow == second.FileIndexLow, nil
}
