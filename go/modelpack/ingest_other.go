//go:build !windows

package modelpack

import (
	"fmt"
	"os"
	"syscall"
)

// mapPinned maps path read-only. Outside Windows no open refuses other
// writers, and the account stays the boundary (INF-MP13); each pass of the
// pack still checks every span and the whole digest of the bytes it packs.
// It answers the open descriptor too, open until unmap, for
// what the caller reads of the file it mapped.
func mapPinned(path string) ([]byte, *os.File, func(), error) {
	f, err := openPinned(path)
	if err != nil {
		return nil, nil, nil, err
	}
	closed := func() {
		//unchecked: a read-only descriptor; the mapping keeps its pages
		f.Close()
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		closed()
		return nil, nil, nil, fmt.Errorf("%w: %s: not a regular file (%v)", ErrCorrupt, path, err)
	}
	if st.Size() == 0 {
		return nil, f, closed, nil
	}
	if int64(int(st.Size())) != st.Size() {
		closed()
		return nil, nil, nil, fmt.Errorf("%s is too large to map here", path)
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, int(st.Size()), syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		closed()
		return nil, nil, nil, fmt.Errorf("mapping %s: %w", path, err)
	}
	return data, f, func() {
		//unchecked: releasing a read-only mapping; nothing was written through it
		syscall.Munmap(data)
		closed()
	}, nil
}

// fileBusy reports no open as busy: nothing outside Windows refuses one.
func fileBusy(error) bool { return false }
