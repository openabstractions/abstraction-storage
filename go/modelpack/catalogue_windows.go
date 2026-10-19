package modelpack

import (
	"errors"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// removePlain removes the name r records through one handle: it opens the
// file for deletion with other writers and deleters refused, checks that it
// is a regular file of exactly names names with r's size and identity, and
// marks that handle's file for deletion. A file another program holds open
// without delete sharing, as a loader reading it does, is a sharing
// violation and stays.
func removePlain(r Representation, names int) error {
	p, err := windows.UTF16PtrFromString(r.Path)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p, windows.DELETE|windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return &os.PathError{Op: "open", Path: r.Path, Err: os.ErrNotExist}
		}
		return &os.PathError{Op: "open", Path: r.Path, Err: err}
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return err
	}
	size := int64(info.FileSizeHigh)<<32 | int64(info.FileSizeLow)
	identity := fmt.Sprintf("%08x:%08x%08x:%08x%08x", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow,
		info.LastWriteTime.HighDateTime, info.LastWriteTime.LowDateTime)
	switch {
	case info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0:
		return errors.New("it is no regular file")
	case int64(info.NumberOfLinks) != int64(names):
		return fmt.Errorf("the file has %d names, and the catalogue records %d", info.NumberOfLinks, names)
	case size != r.Size || identity != r.Identity:
		return errors.New("it holds another file than the one recorded")
	}
	disposition := struct{ DeleteFile bool }{true}
	err = windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, (*byte)(unsafe.Pointer(&disposition)), uint32(unsafe.Sizeof(disposition)))
	// DELETE access was granted at the open: a refusal now, on a file that
	// is not read-only, is a mapped view of it in another program.
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) && info.FileAttributes&windows.FILE_ATTRIBUTE_READONLY == 0 {
		return fmt.Errorf("%w: %v", errMapped, err)
	}
	return err
}

// errMapped is a deletion a mapped view of the file refused.
var errMapped = errors.New("modelpack: another program maps the file")

// lockFolder takes an exclusive lock on the file at path, made when absent,
// and waits for it; the returned function releases it.
func lockFolder(path string) (func(), error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil,
		windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	var ol windows.Overlapped
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &ol); err != nil {
		//unchecked: closing the lock file this call opened
		windows.CloseHandle(h)
		return nil, &os.PathError{Op: "lock", Path: path, Err: err}
	}
	return func() {
		//unchecked: closing the handle releases the lock as well
		windows.UnlockFileEx(h, 0, 1, 0, &ol)
		//unchecked: closing the lock file this call opened
		windows.CloseHandle(h)
	}, nil
}

// tryLockFolder takes the lock lockFolder takes without waiting: held is
// false while another writer holds it.
func tryLockFolder(path string) (unlock func(), held bool, err error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, false, err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil,
		windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, false, &os.PathError{Op: "open", Path: path, Err: err}
	}
	var ol windows.Overlapped
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ol); err != nil {
		//unchecked: closing the lock file this call opened
		windows.CloseHandle(h)
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_IO_PENDING) {
			return nil, false, nil
		}
		return nil, false, &os.PathError{Op: "lock", Path: path, Err: err}
	}
	return func() {
		//unchecked: closing the handle releases the lock as well
		windows.UnlockFileEx(h, 0, 1, 0, &ol)
		//unchecked: closing the lock file this call opened
		windows.CloseHandle(h)
	}, true, nil
}

// inUse reports a deletion another program's open handle refused: a loader
// reading the file, or a scanner holding it.
func inUse(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, errMapped)
}
