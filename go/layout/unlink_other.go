//go:build !windows

package layout

import "os"

// Unlink removes the name path and leaves the read-only mark storage puts on
// a committed blob (STORAGE-BLOB-READONLY) on the file and its other names.
// unlink(2) changes only the directory, so the
// file's mode stays as it is for every other hard link to it.
func Unlink(path string) error {
	return os.Remove(path)
}
