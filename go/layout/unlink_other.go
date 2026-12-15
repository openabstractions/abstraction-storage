//go:build !windows

package layout

import (
	"os"
)

// Unlink removes the name path and leaves the read-only mark storage puts on
// a committed blob (STORAGE-BLOB-READONLY) on the file and its other names.
// unlink(2) changes only the directory, so the
// file's mode stays as it is for every other hard link to it.
func Unlink(path string) error {
	return os.Remove(path)
}

// UnlinkSame removes path only while the name still leads to the file held
// open as held. A name that leads elsewhere is ErrChanged.
func UnlinkSame(path string, held *os.File) error {
	current, err := os.Lstat(path)
	if err != nil {
		return err
	}
	info, err := held.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(current, info) {
		return &os.PathError{Op: "unlink", Path: path, Err: ErrChanged}
	}
	return os.Remove(path)
}
