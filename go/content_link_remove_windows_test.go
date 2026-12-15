package storage

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func markedReadOnly(t *testing.T, path string) bool {
	t.Helper()
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	attributes, err := syscall.GetFileAttributes(name)
	if err != nil {
		t.Fatalf("attributes of %s: %v", path, err)
	}
	return attributes&syscall.FILE_ATTRIBUTE_READONLY != 0
}

// A committed result linked into an app's folder is a second
// name of the sealed blob. Removing the blob the way the Storage page does
// takes only the store's name: the app's name keeps its bytes and the
// read-only mark the blob carried.
func TestLinkedResultRemovesOnWindows(t *testing.T) {
	store, err := NewContentStore("fixture", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("model weights")
	_, digest := deliver(t, store, body)
	blob := requireSealed(t, store, digest, body)
	linked := filepath.Join(t.TempDir(), "app", "model.safetensors")
	if err := os.MkdirAll(filepath.Dir(linked), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(blob, linked); err != nil {
		t.Fatal(err)
	}
	if !markedReadOnly(t, linked) {
		t.Fatal("the linked name lacks the blob's read-only mark")
	}

	if err := store.Remove(digest); err != nil {
		t.Fatalf("remove the linked blob: %v", err)
	}
	if _, err := os.Lstat(blob); !os.IsNotExist(err) {
		t.Fatalf("removed blob still named: %v", err)
	}
	if got, err := os.ReadFile(linked); err != nil || string(got) != string(body) {
		t.Fatalf("the app's name lost its bytes: %q %v", got, err)
	}
	if !markedReadOnly(t, linked) {
		t.Fatal("removing the store's name cleared the read-only mark of the app's name")
	}
	t.Cleanup(func() { _ = os.Chmod(linked, 0600) })
}
