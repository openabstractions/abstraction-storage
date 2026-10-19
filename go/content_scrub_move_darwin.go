package storage

import (
	"context"
	"os"

	"github.com/openabstractions/abstraction-identity/fileid"
	"golang.org/x/sys/unix"
)

// moveNoReplace renames fromName in fromDir to toName in toDir relative to
// the held folders, and never replaces a file at toName (RENAME_EXCL).
// POSIX renames by name, so exact is false and the caller checks what moved.
func moveNoReplace(ctx context.Context, fromDir *os.File, fromName string, toDir *os.File, toName string, _ fileid.FileID) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := unix.RenameatxNp(int(fromDir.Fd()), fromName, int(toDir.Fd()), toName, unix.RENAME_EXCL); err != nil {
		return false, &os.LinkError{Op: "renameatx_np", Old: fromName, New: toName, Err: err}
	}
	return false, nil
}
