package storage

import (
	"os"
	"sync"
	"testing"
)

// A writer whose flush open is refused because another writer marked the
// reservation read-only commits it, also when that other writer renames the
// reservation into blobs/ between this writer's looks at it.
func TestContentCommitRefusedOpenWhileAnotherWriterRenames(t *testing.T) {
	store, ref, digest := placeFixture(t)
	from := store.Path(ref)
	if err := markReadOnly(from); err != nil {
		t.Fatal(err)
	}
	old := statReservation
	var once sync.Once
	statReservation = func(path string) (os.FileInfo, error) {
		info, err := old(path)
		if path == from {
			once.Do(func() {
				if err := os.Rename(from, store.blob(hexOf(digest))); err != nil {
					t.Error(err)
				}
			})
		}
		return info, err
	}
	t.Cleanup(func() { statReservation = old })
	if err := store.Commit(ref); err != nil {
		t.Fatalf("commit answered %v while the other writer renamed the reservation", err)
	}
	requireSealed(t, store, digest, []byte("flushed bytes"))
}
