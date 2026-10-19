//go:build windows

package layout

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func unlinkAttributes(t *testing.T, path string) uint32 {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	a, err := windows.GetFileAttributes(name)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// Both delete paths remove one hard link of a read-only file and leave the
// mark on the other name, and a plain file of one name goes as os.Remove
// takes it.
func TestUnlinkKeepsTheReadOnlyMarkOfOtherLinks(t *testing.T) {
	for _, clearing := range []bool{false, true} {
		t.Run(map[bool]string{false: "disposition-ex", true: "clear-and-restore"}[clearing], func(t *testing.T) {
			forceClearing = clearing
			t.Cleanup(func() { forceClearing = false })
			dir := t.TempDir()
			blob := filepath.Join(dir, "blob")
			if err := os.WriteFile(blob, []byte("weights"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(blob, 0o444); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(dir, "lent.gguf")
			if err := os.Link(blob, link); err != nil {
				t.Fatal(err)
			}
			if err := Unlink(link); err != nil {
				t.Fatalf("unlink: %v", err)
			}
			if _, err := os.Lstat(link); !os.IsNotExist(err) {
				t.Fatalf("link survived: %v", err)
			}
			if unlinkAttributes(t, blob)&windows.FILE_ATTRIBUTE_READONLY == 0 {
				t.Fatal("unlinking a hard link cleared the blob's read-only mark")
			}
			if f, err := os.OpenFile(blob, os.O_WRONLY, 0); err == nil {
				_ = f.Close()
				t.Fatal("the blob opened for writing after the unlink")
			}
			plain := filepath.Join(dir, "plain")
			if err := os.WriteFile(plain, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := Unlink(plain); err != nil {
				t.Fatalf("unlink a writable file: %v", err)
			}
			if err := Unlink(plain); !os.IsNotExist(err) {
				t.Fatalf("unlink a missing name: %v", err)
			}
		})
	}
}
