//go:build !windows

package storage

import (
	"os"
	"testing"
)

// blockReservationOpen leaves the owner only write permission, so a writer's
// open for its flush fails while the reservation stays writable. The returned
// function releases it.
func blockReservationOpen(t *testing.T, path string) func() {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("a superuser opens any mode")
	}
	if err := os.Chmod(path, 0o200); err != nil {
		t.Fatal(err)
	}
	release := func() { _ = os.Chmod(path, 0o600) }
	t.Cleanup(release)
	return release
}
