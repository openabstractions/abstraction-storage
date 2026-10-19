//go:build !unix && !windows

package layout

import (
	"fmt"
	"os"
	"runtime"
)

func readEntry(string, bool) (Entry, error) {
	return Entry{}, fmt.Errorf("no owner check on %s", runtime.GOOS)
}

func readHandleEntry(f *os.File) (Entry, error) {
	return Entry{Path: f.Name()}, fmt.Errorf("no owner check on %s", runtime.GOOS)
}
