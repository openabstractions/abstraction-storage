package storage

import "os"

// markReadOnly marks a committed blob read-only: POSIX mode without write bits,
// FILE_ATTRIBUTE_READONLY on Windows. A link that lends the blob into an
// engine's folder shares the mark, so nothing writes the stored bytes in place
// through it. The mark is protection for this store's own bytes; a filesystem
// that cannot hold it leaves the blob as it was.
func markReadOnly(path string) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o222 == 0 {
		return err
	}
	return os.Chmod(path, info.Mode().Perm()&^0o222)
}

// clearReadOnly gives the owner write permission back, so the blob can be
// replaced or deleted the same way on every platform.
func clearReadOnly(path string) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o200 != 0 {
		return err
	}
	return os.Chmod(path, info.Mode().Perm()|0o200)
}

// readOnly reports whether path is a regular file without the owner's write
// permission: the mark Commit puts on a reservation once its bytes are flushed.
func readOnly(path string) bool {
	info, err := statReservation(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o200 == 0
}

// statReservation looks at a reservation another writer may change at any
// moment; tests replace it to place the other writer's step between two looks.
var statReservation = os.Lstat
