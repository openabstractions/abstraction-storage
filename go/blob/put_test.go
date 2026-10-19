package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	storage "github.com/openabstractions/abstraction-storage/go"
	digestfmt "github.com/openabstractions/abstraction-storage/go/digest"
)

// fixture answers a content store with another writer's reservation midway
// and a Place writer's shared location, the bytes Put writes and their digest.
type fixture struct {
	store          *storage.ContentStore
	data           []byte
	digest         string
	midway, shared storage.Ref
	incoming       []string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	store, err := storage.NewContentStore("blob-test", filepath.Join(t.TempDir(), "content"))
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("bytes put once. "), 64)
	sum := sha256.Sum256(data)
	f := &fixture{store: store, data: data, digest: digestfmt.Hex(sum[:])}
	if f.midway, err = store.Reserve(f.digest, int64(len(data))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.Path(f.midway), data[:10], 0o600); err != nil {
		t.Fatal(err)
	}
	if f.shared, err = store.Place(f.digest, int64(len(data))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.Path(f.shared), data[:20], 0o600); err != nil {
		t.Fatal(err)
	}
	f.incoming = f.names(t)
	return f
}

func (f *fixture) names(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(f.store.Path(f.midway)))
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// untouched fails unless the other writers' bytes and the incoming folder
// are as the fixture left them.
func (f *fixture) untouched(t *testing.T, after string) {
	t.Helper()
	if names := f.names(t); !slices.Equal(names, f.incoming) {
		t.Fatalf("incoming after %s: %v, want %v", after, names, f.incoming)
	}
	holds(t, f.store.Path(f.midway), f.data[:10], "the other writer's reservation")
	holds(t, f.store.Path(f.shared), f.data[:20], "the shared location")
}

func (f *fixture) unpublished(t *testing.T, after string) {
	t.Helper()
	if _, ok := f.store.Find(f.digest); ok {
		t.Fatalf("%s published the digest", after)
	}
}

func holds(t *testing.T, path string, want []byte, who string) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%s was touched: %v", who, err)
	}
}

func bytesOf(data []byte) func(io.Writer) error {
	return func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	}
}

// Two concurrent Puts of one digest, each writing into its own reservation
// at once, both answer the committed blob, and the other writers' bytes
// stay; the other writer's later commit acknowledges the blob and removes
// its reservation.
func TestConcurrentPutsBothAnswerTheBlob(t *testing.T) {
	f := newFixture(t)
	var wg, writing sync.WaitGroup
	refs := make([]storage.Ref, 2)
	errs := make([]error, 2)
	writing.Add(len(refs))
	for i := range refs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			refs[i], errs[i] = Put(context.Background(), f.store, f.digest, int64(len(f.data)), func(w io.Writer) error {
				writing.Done()
				writing.Wait()
				return bytesOf(f.data)(w)
			})
		}()
	}
	wg.Wait()
	found, ok := f.store.Find(f.digest)
	if !ok {
		t.Fatal("Put committed nothing")
	}
	for i := range refs {
		if errs[i] != nil || f.store.Path(refs[i]) != f.store.Path(found) {
			t.Fatalf("Put %d answered %+v, %v; want the blob", i, refs[i], errs[i])
		}
	}
	holds(t, f.store.Path(found), f.data, "the committed blob")
	f.untouched(t, "two Puts")
	if err := f.store.Commit(f.midway); err != nil {
		t.Fatal("the other writer's later commit:", err)
	}
	if _, err := os.Stat(f.store.Path(f.midway)); !os.IsNotExist(err) {
		t.Fatal("the other writer's reservation stays after its commit", err)
	}
}

// A Put whose write fails, whose bytes are wrong or whose commit fails
// discards its own reservation alone and publishes nothing.
func TestFailedPutDiscardsOnlyItsOwnReservation(t *testing.T) {
	f := newFixture(t)
	size := int64(len(f.data))
	other := bytes.Repeat([]byte{'x'}, len(f.data))
	cases := map[string]func(io.Writer) error{
		"a failing write": func(w io.Writer) error {
			_, err := w.Write(f.data[:5])
			return errors.Join(err, errors.New("the producer failed"))
		},
		"a wrong digest": bytesOf(other),
		"a short write":  bytesOf(f.data[:len(f.data)-1]),
		"a long write":   bytesOf(append(slices.Clone(f.data), 'x')),
		"a long write whose refusal is ignored": func(w io.Writer) error {
			_, _ = w.Write(f.data)
			_, _ = w.Write([]byte{'x'})
			return nil
		},
	}
	for name, write := range cases {
		if _, err := Put(context.Background(), f.store, f.digest, size, write); err == nil {
			t.Fatalf("Put answered success after %s", name)
		}
		f.untouched(t, name)
		f.unpublished(t, name)
	}

	// A folder under the blob's name fails the commit after the bytes are
	// written; the next Put commits once it is gone.
	blobDir := filepath.Join(filepath.Dir(filepath.Dir(f.store.Path(f.midway))), "blobs", "sha256-"+f.digest[len("sha256:"):])
	if err := os.Mkdir(blobDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Put(context.Background(), f.store, f.digest, size, bytesOf(f.data)); err == nil {
		t.Fatal("Put answered success with its publication refused")
	}
	f.untouched(t, "a failed commit")
	if err := os.Remove(blobDir); err != nil {
		t.Fatal(err)
	}
	if _, err := Put(context.Background(), f.store, f.digest, size, bytesOf(f.data)); err != nil {
		t.Fatal(err)
	}
	f.untouched(t, "a Put")
}

// refusing refuses every Commit without touching the reservation.
type refusing struct{ *storage.ContentStore }

func (refusing) Commit(storage.Ref) error { return errors.New("commit refused") }

func TestRefusedCommitDiscardsOnlyItsOwnReservation(t *testing.T) {
	f := newFixture(t)
	if _, err := Put(context.Background(), refusing{f.store}, f.digest, int64(len(f.data)), bytesOf(f.data)); err == nil {
		t.Fatal("Put answered success with its commit refused")
	}
	f.untouched(t, "a refused commit")
	f.unpublished(t, "a refused commit")
}

// filled hands out reservations that already hold a byte, which Put refuses.
type filled struct{ *storage.ContentStore }

func (s filled) Reserve(digest string, size int64) (storage.Ref, error) {
	ref, err := s.ContentStore.Reserve(digest, size)
	if err == nil {
		err = os.WriteFile(s.Path(ref), []byte{0}, 0o600)
	}
	return ref, err
}

func TestPutRefusesAReservationHoldingBytes(t *testing.T) {
	f := newFixture(t)
	called := false
	if _, err := Put(context.Background(), filled{f.store}, f.digest, int64(len(f.data)), func(w io.Writer) error {
		called = true
		return bytesOf(f.data)(w)
	}); err == nil || called {
		t.Fatalf("Put wrote into a reservation holding bytes: %v, write called %v", err, called)
	}
	f.untouched(t, "a refused reservation")
	f.unpublished(t, "a refused reservation")
}

// A cancelled context commits nothing, before or during the write.
func TestCancelledPutCommitsNothing(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	if _, err := Put(ctx, f.store, f.digest, int64(len(f.data)), func(w io.Writer) error { called = true; return nil }); !errors.Is(err, context.Canceled) || called {
		t.Fatalf("a cancelled Put answered %v, write called %v", err, called)
	}
	ctx, cancel = context.WithCancel(context.Background())
	if _, err := Put(ctx, f.store, f.digest, int64(len(f.data)), func(w io.Writer) error {
		err := bytesOf(f.data)(w)
		cancel()
		return err
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("a Put cancelled during its write answered %v", err)
	}
	f.untouched(t, "a cancelled Put")
	f.unpublished(t, "a cancelled Put")
}

// placeOnly is a store without Reserving. commitErr fails its Commit.
type placeOnly struct {
	s         *storage.ContentStore
	commitErr error
}

func (p placeOnly) Name() string                           { return p.s.Name() }
func (p placeOnly) Find(digest string) (storage.Ref, bool) { return p.s.Find(digest) }
func (p placeOnly) Place(digest string, size int64) (storage.Ref, error) {
	return p.s.Place(digest, size)
}
func (p placeOnly) Path(r storage.Ref) string { return p.s.Path(r) }
func (p placeOnly) Commit(r storage.Ref) error {
	if p.commitErr != nil {
		return p.commitErr
	}
	return p.s.Commit(r)
}

// Through a store that offers only Place, Put creates the shared location
// itself and never truncates or removes it: a failed commit, wrong bytes and
// a cancellation leave it for the store's recovery, and a location holding
// bytes is refused and kept.
func TestPlaceOnlyPutNeverRemovesTheLocation(t *testing.T) {
	f := newFixture(t)
	size := int64(len(f.data))
	shared := f.store.Path(f.shared)
	clear := func() {
		if err := os.Remove(shared); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := Put(context.Background(), placeOnly{s: f.store}, f.digest, size, bytesOf(f.data)); err == nil {
		t.Fatal("Put wrote over another writer's shared location")
	}
	holds(t, shared, f.data[:20], "the shared location")

	clear()
	if _, err := Put(context.Background(), placeOnly{s: f.store, commitErr: errors.New("refused")}, f.digest, size, bytesOf(f.data)); err == nil {
		t.Fatal("Put answered success with its commit refused")
	}
	holds(t, shared, f.data, "the failed Put's shared location")

	clear()
	if _, err := Put(context.Background(), placeOnly{s: f.store}, f.digest, size, bytesOf(f.data[1:])); err == nil {
		t.Fatal("Put committed a short write")
	}
	holds(t, shared, f.data[1:], "the short Put's shared location")

	clear()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Put(ctx, placeOnly{s: f.store}, f.digest, size, bytesOf(f.data)); err == nil {
		t.Fatal("a cancelled Put answered success")
	}
	holds(t, shared, nil, "the cancelled Put's shared location")
	holds(t, f.store.Path(f.midway), f.data[:10], "the other writer's reservation")
	f.unpublished(t, "a failed Place-only Put")

	clear()
	ref, err := Put(context.Background(), placeOnly{s: f.store}, f.digest, size, bytesOf(f.data))
	if err != nil {
		t.Fatal(err)
	}
	holds(t, f.store.Path(ref), f.data, "the committed blob")
	holds(t, f.store.Path(f.midway), f.data[:10], "the other writer's reservation")
}

// readOnly offers Find and Place alone.
type readOnly struct{ storage.Store }

func TestPutRefusesAStoreWithoutLocalAndWritable(t *testing.T) {
	f := newFixture(t)
	if _, err := Put(context.Background(), readOnly{f.store}, f.digest, int64(len(f.data)), bytesOf(f.data)); !errors.Is(err, storage.ErrReadOnly) {
		t.Fatalf("Put through a read-only store answered %v", err)
	}
	f.untouched(t, "a read-only Put")
}
