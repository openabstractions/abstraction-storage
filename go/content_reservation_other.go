//go:build !windows

package storage

import (
	"errors"
	"io/fs"
	"os"
)

// openReservation opens a reservation for its flush. POSIX lets another writer
// rename it while the handle is open. A reservation without write permission
// opens for reading, which fsync accepts.
func openReservation(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, fs.ErrPermission) {
		return os.Open(path)
	}
	return f, err
}
