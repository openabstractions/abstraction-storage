package layout

import (
	"os"
	"path/filepath"
)

// AccountRuntimeDir is the account's runtime folder, $XDG_RUNTIME_DIR, where
// a desktop session keeps its endpoints, such as the session bus. A value
// that is empty or not absolute names no folder and is refused.
func AccountRuntimeDir() (string, error) {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" || !filepath.IsAbs(dir) {
		return "", refuse(NoProfileFolder, "", "XDG_RUNTIME_DIR names no absolute folder")
	}
	return dir, nil
}
