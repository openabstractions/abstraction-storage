//go:build !windows

package modelfiles

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// FileBinding answers the identity of the open file descriptor h as one
// string: its device, inode, size, modification and change times. A file
// changed while nobody held it reads another binding: a write changes its
// change time.
func FileBinding(h uintptr) (string, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(h), &st); err != nil {
		return "", fmt.Errorf("modelfiles: the file's identity: %w", err)
	}
	return fmt.Sprintf("posix:%d:%d:%d:%d.%09d:%d.%09d", uint64(st.Dev), uint64(st.Ino), st.Size,
		st.Mtim.Sec, st.Mtim.Nsec, st.Ctim.Sec, st.Ctim.Nsec), nil
}

// FileBindingJournal is FileBinding; a POSIX binding needs no journal.
func FileBindingJournal(h uintptr) (binding string, journal error, err error) {
	binding, err = FileBinding(h)
	return binding, nil, err
}
