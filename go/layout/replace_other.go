//go:build !windows

package layout

import "os"

// Replace renames from over to. A POSIX rename replaces a file without
// reading its mode, and the replaced file's other names keep theirs.
func Replace(from, to string) error {
	return os.Rename(from, to)
}
