package storage

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// publishExclusive renames from to to and refuses an existing to, so a blob
// another writer committed stays as it is. An existing to answers an error
// matching fs.ErrExist.
func publishExclusive(from, to string) error {
	src, err := windows.UTF16PtrFromString(extendedPath(from))
	if err != nil {
		return &os.LinkError{Op: "publish", Old: from, New: to, Err: err}
	}
	dst, err := windows.UTF16PtrFromString(extendedPath(to))
	if err != nil {
		return &os.LinkError{Op: "publish", Old: from, New: to, Err: err}
	}
	if err := windows.MoveFileEx(src, dst, windows.MOVEFILE_WRITE_THROUGH); err != nil {
		if errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_FILE_EXISTS) {
			err = fs.ErrExist
		}
		return &os.LinkError{Op: "publish", Old: from, New: to, Err: err}
	}
	return nil
}

// extendedPath gives a long absolute path the \\?\ form, as os.Rename does,
// so a store under a long root publishes the same way as a short one.
func extendedPath(path string) string {
	path = filepath.Clean(path)
	switch {
	case len(path) < 248, !filepath.IsAbs(path), strings.HasPrefix(path, `\\?\`), strings.HasPrefix(path, `\\.\`):
		return path
	case strings.HasPrefix(path, `\\`):
		return `\\?\UNC\` + path[2:]
	}
	return `\\?\` + path
}
