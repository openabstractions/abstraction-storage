package modelpack

import (
	"errors"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// mapPinned maps path read-only through a handle that refuses other
// writers and deleters (openPinned): until unmap, the bytes a pack hashes
// are the bytes it encodes. A file another program holds open for writing
// is a sharing violation (fileBusy). It answers the pinned handle too, open
// until unmap, for what the caller reads of the file it holds.
func mapPinned(path string) ([]byte, *os.File, func(), error) {
	f, err := openPinned(path)
	if err != nil {
		return nil, nil, nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		//unchecked: a read-only handle; the stat error is returned
		f.Close()
		return nil, nil, nil, fmt.Errorf("%w: %s: not a regular file (%v)", ErrCorrupt, path, err)
	}
	size := st.Size()
	if size == 0 {
		return nil, f, func() {
			//unchecked: a read-only handle of an empty file
			f.Close()
		}, nil
	}
	h, err := windows.CreateFileMapping(windows.Handle(f.Fd()), nil, windows.PAGE_READONLY, uint32(size>>32), uint32(size), nil)
	if err != nil {
		//unchecked: a read-only handle; the mapping error is returned
		f.Close()
		return nil, nil, nil, fmt.Errorf("mapping %s: %w", path, err)
	}
	addr, err := windows.MapViewOfFile(h, windows.FILE_MAP_READ, 0, 0, uintptr(size))
	if err != nil {
		//unchecked: closing this call's own mapping handle; the view error is returned
		windows.CloseHandle(h)
		//unchecked: as above
		f.Close()
		return nil, nil, nil, fmt.Errorf("mapping %s: %w", path, err)
	}
	p := *(*unsafe.Pointer)(unsafe.Pointer(&addr))
	data := unsafe.Slice((*byte)(p), size)
	return data, f, func() {
		//unchecked: releasing a read-only view; nothing was written through it
		windows.UnmapViewOfFile(addr)
		//unchecked: as above
		windows.CloseHandle(h)
		//unchecked: as above
		f.Close()
	}, nil
}

// fileBusy reports an open refused because another program holds the file
// open in a way the pinned open excludes.
func fileBusy(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}
