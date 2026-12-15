//go:build !windows

package modelpack

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// removePlain removes the plain file r names relative to its open parent
// folder (INF-MP16): it opens the folder without following a link, reads
// the entry through that folder's descriptor without following a link,
// requires a regular file of exactly names names with r's size and
// identity, and unlinks that name through the same descriptor. A folder renamed or
// replaced by a link meanwhile is never followed. Outside Windows no open
// refuses other writers, and only a program of the person's account can
// replace the name between the check and the unlink (INF-MP13).
func removePlain(r Representation, names int) error {
	clean := filepath.Clean(r.Path)
	dir, name := filepath.Dir(clean), filepath.Base(clean)
	if name == "" || name == "." || name == ".." || name == string(filepath.Separator) {
		return fmt.Errorf("%s names no file", r.Path)
	}
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return &os.PathError{Op: "open", Path: dir, Err: os.ErrNotExist}
		}
		return &os.PathError{Op: "open", Path: dir, Err: err}
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return &os.PathError{Op: "stat", Path: r.Path, Err: os.ErrNotExist}
		}
		return &os.PathError{Op: "stat", Path: r.Path, Err: err}
	}
	switch {
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		return errors.New("it is no regular file")
	case names < 1 || uint64(st.Nlink) != uint64(names):
		return fmt.Errorf("the file has %d names, and the catalogue records %d", st.Nlink, names)
	case st.Size != r.Size || statIdentity(&st) != r.Identity:
		return errors.New("it holds another file than the one recorded")
	}
	if err := unix.Unlinkat(fd, name, 0); err != nil {
		return &os.PathError{Op: "unlink", Path: r.Path, Err: err}
	}
	return nil
}

// statIdentity names a file as fileIdentity does: its device, inode and
// modification time.
func statIdentity(st *unix.Stat_t) string {
	sec, nsec := st.Mtim.Unix()
	return fmt.Sprintf("%x:%x:%x", uint64(st.Dev), uint64(st.Ino), sec*1e9+nsec)
}

// lockFolder takes an exclusive lock on the file at path, made when absent,
// and waits for it; the returned function releases it.
func lockFolder(path string) (func(), error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	for {
		err = unix.Flock(fd, unix.LOCK_EX)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		unix.Close(fd)
		return nil, &os.PathError{Op: "lock", Path: path, Err: err}
	}
	return func() {
		//unchecked: closing the descriptor releases the lock as well
		unix.Flock(fd, unix.LOCK_UN)
		unix.Close(fd)
	}, nil
}

// tryLockFolder takes the lock lockFolder takes without waiting: held is
// false while another writer holds it.
func tryLockFolder(path string) (unlock func(), held bool, err error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, false, &os.PathError{Op: "open", Path: path, Err: err}
	}
	for {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if errors.Is(err, unix.EWOULDBLOCK) {
		unix.Close(fd)
		return nil, false, nil
	}
	if err != nil {
		unix.Close(fd)
		return nil, false, &os.PathError{Op: "lock", Path: path, Err: err}
	}
	return func() {
		//unchecked: closing the descriptor releases the lock as well
		unix.Flock(fd, unix.LOCK_UN)
		unix.Close(fd)
	}, true, nil
}

// inUse is false here: an open file's name is unlinked, and its readers
// keep their bytes until they close it.
func inUse(error) bool { return false }

// renameOver renames from over to in one step.
func renameOver(from, to string) error { return os.Rename(from, to) }

// openGuard opens path for reading. A POSIX system refuses no writer.
func openGuard(path string) (*os.File, error) { return os.Open(path) }

// sameContentBinding reports that two bindings name one file of one size
// and modification time: "posix:<dev>:<ino>:<size>:<mtime>" and the change
// time after it may differ.
func sameContentBinding(a, b string) bool {
	return bindingHead(a, 5) != "" && bindingHead(a, 5) == bindingHead(b, 5)
}

// renameAside gives the file at from the name to; an existing to is never
// replaced: the new name is a link, made only where none is.
func renameAside(from, to string) error {
	if err := os.Link(from, to); err != nil {
		return err
	}
	return os.Remove(from)
}
