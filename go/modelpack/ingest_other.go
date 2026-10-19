//go:build !windows

package modelpack

import (
	"fmt"
	"syscall"
)

// mapPinned maps path read-only. Outside Windows no open refuses other
// writers, and the account stays the boundary (INF-MP13); each pass of the
// pack still checks every span and the whole digest of the bytes it packs
// (INF-MP15).
func mapPinned(path string) ([]byte, func(), error) {
	f, err := openPinned(path)
	if err != nil {
		return nil, nil, err
	}
	//unchecked: the mapping keeps the pages; the descriptor is not needed after mmap
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: %s: not a regular file (%v)", ErrCorrupt, path, err)
	}
	if st.Size() == 0 {
		return nil, func() {}, nil
	}
	if int64(int(st.Size())) != st.Size() {
		return nil, nil, fmt.Errorf("%s is too large to map here", path)
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, int(st.Size()), syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return nil, nil, fmt.Errorf("mapping %s: %w", path, err)
	}
	return data, func() {
		//unchecked: releasing a read-only mapping; nothing was written through it
		syscall.Munmap(data)
	}, nil
}

// fileBusy reports no open as busy: nothing outside Windows refuses one.
func fileBusy(error) bool { return false }
