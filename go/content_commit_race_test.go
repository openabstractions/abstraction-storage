package storage

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Two writers, each with its own store on one root, commit the same
// delivered bytes at once while the blobs-directory flush fails at random.
// A failed flush waits before it answers, so the other writer acknowledges
// the blob inside that window. Whenever either writer was told the blob is
// committed, the blob is findable afterwards with its bytes.
func TestContentCommitConcurrentWritersKeepAReportedBlob(t *testing.T) {
	body := []byte("bytes two writers commit at once")
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(body))
	injected := errors.New("injected directory flush failure")
	random := rand.New(rand.NewSource(time.Now().UnixNano()))
	var mu sync.Mutex
	old := syncDir
	syncDir = func(dir string) error {
		mu.Lock()
		fail := random.Intn(2) == 0
		mu.Unlock()
		if fail {
			time.Sleep(time.Millisecond)
			return injected
		}
		return old(dir)
	}
	t.Cleanup(func() { syncDir = old })

	const iterations = 300
	raced := 0
	for i := range iterations {
		root := filepath.Join(t.TempDir(), "store")
		var stores [2]*ContentStore
		for w := range stores {
			s, err := NewContentStore(fmt.Sprintf("writer-%d", w), root)
			if err != nil {
				t.Fatal(err)
			}
			stores[w] = s
		}
		ref, err := stores[0].Place(digest, int64(len(body)))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(stores[0].Path(ref), body, 0o600); err != nil {
			t.Fatal(err)
		}
		var errs [2]error
		var start, done sync.WaitGroup
		start.Add(1)
		for w := range stores {
			done.Add(1)
			go func() {
				defer done.Done()
				r, err := stores[w].Place(digest, int64(len(body)))
				if err != nil {
					errs[w] = err
					return
				}
				start.Wait()
				errs[w] = stores[w].Commit(r)
			}()
		}
		start.Done()
		done.Wait()
		if errs[0] != nil && errs[1] != nil {
			continue
		}
		if (errs[0] == nil) != (errs[1] == nil) {
			raced++
		}
		found, ok := stores[0].Find(digest)
		if !ok {
			t.Fatalf("iteration %d: a blob reported committed is gone (writer errors %v, %v)", i, errs[0], errs[1])
		}
		if got, err := os.ReadFile(Locator(found)); err != nil || string(got) != string(body) {
			t.Fatalf("iteration %d: the committed blob reads %q %v", i, got, err)
		}
	}
	if raced == 0 {
		t.Fatalf("no iteration of %d had one writer fail while the other succeeded", iterations)
	}
}

// Two writers, each with its own store on one root, commit the same delivered
// bytes at once with every flush working. Each writer answers committed and
// the blob is findable with its bytes: a writer that finds the reservation
// read-only, renamed or held by the other writer leaves it to that writer.
func TestContentCommitConcurrentWritersBothCommit(t *testing.T) {
	body := []byte("bytes two writers deliver and commit at once")
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(body))
	const iterations = 300
	for i := range iterations {
		root := filepath.Join(t.TempDir(), "store")
		var stores [2]*ContentStore
		for w := range stores {
			s, err := NewContentStore(fmt.Sprintf("writer-%d", w), root)
			if err != nil {
				t.Fatal(err)
			}
			stores[w] = s
		}
		ref, err := stores[0].Place(digest, int64(len(body)))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(stores[0].Path(ref), body, 0o600); err != nil {
			t.Fatal(err)
		}
		var errs [2]error
		var start, done sync.WaitGroup
		start.Add(1)
		for w := range stores {
			done.Add(1)
			go func() {
				defer done.Done()
				start.Wait()
				errs[w] = stores[w].Commit(ref)
			}()
		}
		start.Done()
		done.Wait()
		if errs[0] != nil || errs[1] != nil {
			t.Fatalf("iteration %d: writer errors %v, %v", i, errs[0], errs[1])
		}
		requireSealed(t, stores[0], digest, body)
		if _, err := os.Lstat(stores[0].Path(ref)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("iteration %d: a reservation stayed beside the committed blob: %v", i, err)
		}
	}
}

// A reservation marked read-only was flushed by the writer that marked it,
// which crashed or is about to rename it. The next writer commits it with
// those bytes and keeps the reservation until the rename.
func TestContentCommitCompletesAReservationAnotherWriterFinished(t *testing.T) {
	store, ref, digest := placeFixture(t)
	if err := markReadOnly(store.Path(ref)); err != nil {
		t.Fatal(err)
	}
	if err := store.Commit(ref); err != nil {
		t.Fatalf("commit of a finished reservation answered %v", err)
	}
	found, ok := store.Find(digest)
	if !ok {
		t.Fatal("the finished reservation was discarded")
	}
	if got, err := os.ReadFile(Locator(found)); err != nil || string(got) != "flushed bytes" {
		t.Fatalf("the committed blob reads %q %v", got, err)
	}
}

// A writer that cannot open a writable reservation for its flush keeps it with
// its bytes and answers unavailable; the writer holding it commits it.
func TestContentCommitKeepsAReservationItCannotOpen(t *testing.T) {
	store, ref, digest := placeFixture(t)
	release := blockReservationOpen(t, store.Path(ref))
	if err := store.Commit(ref); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("commit of a reservation it cannot open answered %v, want unavailable", err)
	}
	if _, ok := store.Find(digest); ok {
		t.Fatal("an unflushed reservation is findable")
	}
	release()
	requireReservation(t, store.Path(ref), "flushed bytes")
}

// A writer whose own flush fails after another writer flushed and marked the
// reservation leaves it to that writer.
func TestContentCommitFlushFailureKeepsAReservationAnotherWriterMarked(t *testing.T) {
	store, ref, _ := placeFixture(t)
	injected := errors.New("injected fsync failure")
	old := syncFile
	syncFile = func(f *os.File) error {
		if err := markReadOnly(f.Name()); err != nil {
			t.Error(err)
		}
		return injected
	}
	t.Cleanup(func() { syncFile = old })
	if err := store.Commit(ref); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("commit answered %v, want unavailable", err)
	}
	requireReservation(t, store.Path(ref), "flushed bytes")
}

func requireReservation(t *testing.T, path, body string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != body {
		t.Fatalf("the reservation reads %q %v", got, err)
	}
}
