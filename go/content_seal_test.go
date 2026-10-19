package storage

import (
	"crypto/sha256"
	"fmt"
	"os"
	"testing"
)

func deliver(t *testing.T, store *ContentStore, body []byte) (Ref, string) {
	t.Helper()
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(body))
	ref, err := store.Place(digest, int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.Path(ref), body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Commit(ref); err != nil {
		t.Fatal(err)
	}
	return ref, digest
}

func requireSealed(t *testing.T, store *ContentStore, digest string, body []byte) string {
	t.Helper()
	found, ok := store.Find(digest)
	if !ok {
		t.Fatal("committed content not found")
	}
	path := store.Path(found)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o222 != 0 {
		t.Fatalf("committed blob mode %v is writable", info.Mode().Perm())
	}
	// A superuser on POSIX writes through any mode; the mark is still set.
	if os.Geteuid() != 0 {
		if f, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
			_, _ = f.Write([]byte("overwrite"))
			_ = f.Close()
			t.Fatal("a committed blob opened for writing")
		}
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(body) {
		t.Fatalf("committed bytes %q %v", got, err)
	}
	return path
}

func TestContentStoreCommittedBlobIsReadOnly(t *testing.T) {
	store, err := NewContentStore("fixture", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("model weights")
	_, digest := deliver(t, store, body)
	path := requireSealed(t, store, digest, body)

	if err := store.Remove(digest); err != nil {
		t.Fatalf("remove a sealed blob: %v", err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("removed blob still named: %v", err)
	}
	if _, ok := store.Find(digest); ok {
		t.Fatal("removed content is findable")
	}

	_, again := deliver(t, store, body)
	if again != digest {
		t.Fatalf("re-commit digest %s", again)
	}
	requireSealed(t, store, digest, body)
}

// Writers of one digest share one reservation. A delivery that lands after
// the blob was committed replaces the sealed blob and is sealed in turn.
func TestContentStoreCommitReplacesSealedBlob(t *testing.T) {
	store, err := NewContentStore("fixture", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("shared reservation")
	ref, digest := deliver(t, store, body)
	if err := os.WriteFile(store.incoming(hexOf(digest)), body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Commit(ref); err != nil {
		t.Fatalf("commit over a sealed blob: %v", err)
	}
	if _, err := os.Lstat(store.incoming(hexOf(digest))); !os.IsNotExist(err) {
		t.Fatalf("reservation kept: %v", err)
	}
	requireSealed(t, store, digest, body)
}

// A blob an earlier version committed without the mark keeps working and is
// sealed by the next acknowledgement of its delivery.
func TestContentStoreSealsAnUnmarkedBlobLater(t *testing.T) {
	store, err := NewContentStore("fixture", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("installed before the mark")
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(body))
	if err := os.WriteFile(store.blob(hexOf(digest)), body, 0o644); err != nil {
		t.Fatal(err)
	}
	ref, ok := store.Find(digest)
	if !ok {
		t.Fatal("an unmarked blob is not findable")
	}
	if err := store.Commit(ref); err != nil {
		t.Fatal(err)
	}
	requireSealed(t, store, digest, body)
	if err := store.Remove(digest); err != nil {
		t.Fatal(err)
	}
}
