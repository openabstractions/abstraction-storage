package storage

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func placeFixture(t *testing.T) (*ContentStore, Ref, string) {
	t.Helper()
	store, err := NewContentStore("fixture", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("flushed bytes")
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(body))
	ref, err := store.Place(digest, int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.Path(ref), body, 0o600); err != nil {
		t.Fatal(err)
	}
	return store, ref, digest
}

func TestContentCommitFlushesDirectory(t *testing.T) {
	store, ref, digest := placeFixture(t)
	flushed := ""
	old := syncDir
	syncDir = func(dir string) error { flushed = dir; return old(dir) }
	t.Cleanup(func() { syncDir = old })
	if err := store.Commit(ref); err != nil {
		t.Fatal(err)
	}
	r, ok := store.Find(digest)
	if !ok || flushed == "" {
		t.Fatalf("commit found=%v flushed=%q", ok, flushed)
	}
	if want := Locator(r); flushed != filepath.Dir(want) {
		t.Fatalf("flushed %q, blob in %q", flushed, filepath.Dir(want))
	}
}

func TestContentCommitFileFlushFailureDiscards(t *testing.T) {
	store, ref, digest := placeFixture(t)
	injected := errors.New("injected fsync failure")
	old := syncFile
	syncFile = func(*os.File) error { return injected }
	t.Cleanup(func() { syncFile = old })
	if err := store.Commit(ref); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("commit answered %v, want unavailable", err)
	}
	if _, ok := store.Find(digest); ok {
		t.Fatal("bytes of unknown durability are findable")
	}
	if _, err := os.Stat(store.Path(ref)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the reservation was kept: %v", err)
	}
}

// A failed blobs-directory flush keeps the blob it named: its bytes were
// flushed, and another writer may have acknowledged it. The commit answers
// unavailable, and the next acknowledgement flushes and answers success.
func TestContentCommitDirectoryFlushFailureKeepsTheBlob(t *testing.T) {
	store, ref, digest := placeFixture(t)
	injected := errors.New("injected directory flush failure")
	old := syncDir
	syncDir = func(string) error { return injected }
	t.Cleanup(func() { syncDir = old })
	if err := store.Commit(ref); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), injected.Error()) {
		t.Fatalf("commit answered %v, want unavailable with its cause", err)
	}
	r, ok := store.Find(digest)
	if !ok {
		t.Fatal("a blob was removed after a failed directory flush")
	}
	if got, err := os.ReadFile(Locator(r)); err != nil || string(got) != "flushed bytes" {
		t.Fatalf("the blob reads %q %v", got, err)
	}
	syncDir = old
	if err := store.Commit(ref); err != nil {
		t.Fatalf("the next acknowledgement answered %v", err)
	}
}

// A delivery that replaces a committed blob under its digest keeps that blob
// when the directory flush fails: the blob was committed content before this
// commit, and the caller gets the flush failure.
func TestContentCommitKeepsAReplacedBlobOnFlushFailure(t *testing.T) {
	store, ref, digest := placeFixture(t)
	if err := store.Commit(ref); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.incoming(hexOf(digest)), []byte("flushed bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	injected := errors.New("injected directory flush failure")
	old := syncDir
	syncDir = func(string) error { return injected }
	t.Cleanup(func() { syncDir = old })
	if err := store.Commit(ref); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), injected.Error()) {
		t.Fatalf("commit answered %v, want unavailable with its cause", err)
	}
	r, ok := store.Find(digest)
	if !ok {
		t.Fatal("a committed blob was removed after a failed directory flush")
	}
	if got, err := os.ReadFile(Locator(r)); err != nil || string(got) != "flushed bytes" {
		t.Fatalf("the committed blob reads %q %v", got, err)
	}
}

// A second acknowledgement of committed bytes flushes the blobs directory
// before it answers success, and reports a failed flush.
func TestContentCommitAcknowledgementFlushes(t *testing.T) {
	store, ref, digest := placeFixture(t)
	if err := store.Commit(ref); err != nil {
		t.Fatal(err)
	}
	injected := errors.New("injected directory flush failure")
	old := syncDir
	syncDir = func(string) error { return injected }
	t.Cleanup(func() { syncDir = old })
	if err := store.Commit(ref); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("an acknowledgement after a failed flush answered %v", err)
	}
	if _, ok := store.Find(digest); !ok {
		t.Fatal("the committed blob is gone")
	}
	syncDir = old
	if err := store.Commit(ref); err != nil {
		t.Fatalf("an acknowledgement answered %v", err)
	}
}
