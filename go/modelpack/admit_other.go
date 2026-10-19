//go:build !windows

package modelpack

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"github.com/openabstractions/abstraction-identity/fileid"
	"golang.org/x/sys/unix"
)

// openPinned opens path for reading. Outside Windows no open refuses other
// writers; the account stays the boundary (INF-MP13).
func openPinned(path string) (*os.File, error) { return os.Open(path) }

// fileIdentity names the file f holds open: its device, inode and
// modification time.
func fileIdentity(f *os.File) (string, error) {
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return "", errors.New("modelpack: no device and inode for the file")
	}
	return fmt.Sprintf("%x:%x:%x", uint64(sys.Dev), uint64(sys.Ino), st.ModTime().UnixNano()), nil
}

// localVolume refuses a package file that is not on a local volume: the
// volume holding its path must report itself local (fileid.LocalPath). A
// network volume's file can change from another machine.
func localVolume(_ *os.File, path string) error { return fileid.LocalPath(path) }

// freeSpace refuses a volume holding dir with fewer than n bytes free to
// this account.
func freeSpace(dir string, n int64) error {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return &os.PathError{Op: "statfs", Path: dir, Err: err}
	}
	if free := uint64(st.Bavail) * uint64(st.Bsize); free < uint64(n) {
		return fmt.Errorf("%s has %d bytes free, %d are needed", dir, free, n)
	}
	return nil
}

// moveNoReplace is not offered outside Windows: a restore names its file
// with a hard link alone.
func moveNoReplace(_, _ string) error { return errors.ErrUnsupported }
