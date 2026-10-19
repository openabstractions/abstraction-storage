package storage

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openabstractions/abstraction-storage/go/layout"
	"golang.org/x/sys/windows"
)

func readOnlyAttribute(t *testing.T, path string) bool {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	attributes, err := windows.GetFileAttributes(name)
	if err != nil {
		t.Fatal(err)
	}
	return attributes&windows.FILE_ATTRIBUTE_READONLY != 0
}

// The removal service and the quota collector delete through RemoveObserved
// and RetireObserved. Both take a sealed blob; a refused removal keeps the
// mark, and a hard link lent into an engine folder refuses writes.
func TestContentStoreObservedRemovalTakesSealedBlob(t *testing.T) {
	store, err := NewContentStore("runtime-content", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("lent weights")
	_, digest := deliver(t, store, body)
	path := requireSealed(t, store, digest, body)
	if !readOnlyAttribute(t, path) {
		t.Fatal("committed blob lacks FILE_ATTRIBUTE_READONLY")
	}

	engine := filepath.Join(t.TempDir(), "model.gguf")
	if err := os.Link(path, engine); err != nil {
		t.Fatalf("hard-link lend of a sealed blob: %v", err)
	}
	if f, err := os.OpenFile(engine, os.O_WRONLY, 0); err == nil {
		_ = f.Close()
		t.Fatal("the lent link opened the blob for writing")
	}
	// Unlend through the same quarantine-and-remove an engine folder sees.
	if err := windows.Rename(engine, engine+".undo"); err != nil {
		t.Fatal(err)
	}
	if err := layout.Unlink(engine + ".undo"); err != nil {
		t.Fatalf("unlend: %v", err)
	}
	if !readOnlyAttribute(t, path) {
		t.Fatal("unlending the hard link cleared the blob's mark")
	}
	ref, _ := store.Find(digest)
	if err := store.Commit(ref); err != nil {
		t.Fatal(err)
	}
	requireSealed(t, store, digest, body)

	proof, err := store.ObserveRemoval(t.Context(), digest)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveObserved(t.Context(), proof); !errors.Is(err, ErrRemovalBusy) {
		t.Fatalf("removal with a reader: %v", err)
	}
	_ = reader.Close()
	if !readOnlyAttribute(t, path) {
		t.Fatal("a refused removal left the blob writable")
	}
	if err := store.CheckObservedExclusive(t.Context(), proof); err != nil {
		t.Fatalf("exclusive check of a sealed blob: %v", err)
	}
	if err := store.RemoveObserved(t.Context(), proof); err != nil {
		t.Fatalf("observed removal of a sealed blob: %v", err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("removed blob still named: %v", err)
	}

	// Re-commit, then remove through the retire-and-settle path.
	deliver(t, store, body)
	requireSealed(t, store, digest, body)
	proof, err = store.ObserveRemoval(t.Context(), digest)
	if err != nil {
		t.Fatal(err)
	}
	if !proof.CanRetire() {
		t.Skip("temporary folder has no persistent file identity")
	}
	occurrence := strings.Repeat("c", 32)
	if err := store.RetireObserved(t.Context(), proof, occurrence, nil); err != nil {
		t.Fatalf("retire a sealed blob: %v", err)
	}
	settled := false
	if err := store.CompleteRetiredRemoval(t.Context(), digest, proof.Binding(), occurrence, func() error { settled = true; return nil }); err != nil || !settled {
		t.Fatalf("complete retired removal: %v settled=%v", err, settled)
	}
	tombstone, _ := removalTombstone(digest, occurrence)
	if _, err := os.Lstat(filepath.Join(filepath.Dir(path), tombstone)); !os.IsNotExist(err) {
		t.Fatalf("retired blob still named: %v", err)
	}
}
