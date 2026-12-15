package storage

import (
	"os"
	"path/filepath"
	"testing"
)

// A re-delivered blob replaces the committed one while a result linked into
// an app's folder names the committed file: that name keeps its read-only mark.
func TestContentCommitReplacingKeepsTheMarkOnLinkedNames(t *testing.T) {
	store, ref, digest := placeFixture(t)
	body := []byte("flushed bytes")
	if err := store.Commit(ref); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(t.TempDir(), "app", "model.safetensors")
	if err := os.MkdirAll(filepath.Dir(linked), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(store.blob(hexOf(digest)), linked); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(linked, 0o600) })
	if err := os.WriteFile(store.Path(ref), body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Commit(ref); err != nil {
		t.Fatal(err)
	}
	requireSealed(t, store, digest, body)
	if !markedReadOnly(t, linked) {
		t.Fatal("replacing the blob cleared the read-only mark of the app's linked name")
	}
}
