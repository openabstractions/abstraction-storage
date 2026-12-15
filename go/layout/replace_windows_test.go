//go:build windows

package layout

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Replace takes a read-only name and leaves the mark on the replaced file's
// other name, through the direct rename and through the clearing path.
func TestReplaceKeepsTheMarkOnTheReplacedFilesOtherNames(t *testing.T) {
	for _, clearing := range []bool{false, true} {
		forceReplaceClearing = clearing
		dir := t.TempDir()
		to, other, from := filepath.Join(dir, "blob"), filepath.Join(dir, "linked"), filepath.Join(dir, "new")
		if err := os.WriteFile(to, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(to, other); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(to, 0o400); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(from, []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := Replace(from, to); err != nil {
			t.Fatalf("clearing %v: %v", clearing, err)
		}
		if got, _ := os.ReadFile(to); string(got) != "new" {
			t.Fatalf("clearing %v: replaced name holds %q", clearing, got)
		}
		name, _ := syscall.UTF16PtrFromString(other)
		attributes, err := syscall.GetFileAttributes(name)
		if err != nil || attributes&syscall.FILE_ATTRIBUTE_READONLY == 0 {
			t.Fatalf("clearing %v: the other name lost its mark (%#x, %v)", clearing, attributes, err)
		}
		_ = os.Chmod(other, 0o600)
	}
	forceReplaceClearing = false
}

// A replacement the clearing path cannot make leaves the replaced file under
// the name, with its mark.
func TestAFailedReplaceKeepsTheOldFileAndItsMark(t *testing.T) {
	forceReplaceClearing = true
	defer func() { forceReplaceClearing = false }()
	dir := t.TempDir()
	to, from := filepath.Join(dir, "blob"), filepath.Join(dir, "new")
	if err := os.WriteFile(to, []byte("old"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(from, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	held, err := os.Open(from) // shares no delete, so the rename fails
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := Replace(from, to); err == nil {
		t.Fatal("replace succeeded over a held source")
	}
	if got, _ := os.ReadFile(to); string(got) != "old" {
		t.Fatalf("name holds %q", got)
	}
	name, _ := syscall.UTF16PtrFromString(to)
	if attributes, err := syscall.GetFileAttributes(name); err != nil || attributes&syscall.FILE_ATTRIBUTE_READONLY == 0 {
		t.Fatalf("the old file lost its mark (%#x, %v)", attributes, err)
	}
	_ = os.Chmod(to, 0o600)
}
