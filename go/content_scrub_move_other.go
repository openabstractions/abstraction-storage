//go:build !windows && !linux && !darwin

package storage

import (
	"context"
	"errors"
	"os"

	"github.com/openabstractions/abstraction-identity/fileid"
)

// moveNoReplace has no rename that refuses to replace on this platform, so a
// scrub reports a mismatch and moves nothing.
func moveNoReplace(context.Context, *os.File, string, *os.File, string, fileid.FileID) (bool, error) {
	return false, errors.New("storage: this platform has no rename that refuses to replace")
}
