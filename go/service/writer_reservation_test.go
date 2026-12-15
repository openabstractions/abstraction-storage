package service

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	casapi "github.com/openabstractions/abstraction-cas/go/api"
	identity "github.com/openabstractions/abstraction-identity"
	storage "github.com/openabstractions/abstraction-storage/go"
)

// otherWriter is a second writer lifetime over the same ContentStore with
// records of its own, as a second runtime sharing a store.
func (k writerCase) otherWriter(t *testing.T) writeReceiver {
	t.Helper()
	allow := func(ctx context.Context, _ *identity.Peer, _ string) error { return ctx.Err() }
	w, err := newWriters(k.store, allow, k.limit, casapi.BoundedFileStore{MaxBytes: MaxRecordFileBytes}, filepath.Join(t.TempDir(), "other-records.json"), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.close)
	return writeReceiver{writers: w, scope: "account-other", ctx: context.Background()}
}

func (k writerCase) requireCommitted(t *testing.T, digest string, body []byte) {
	t.Helper()
	ref, ok := k.store.ContentStore.Find(digest)
	if !ok {
		t.Fatal("digest not committed")
	}
	if got, err := os.ReadFile(k.store.Path(ref)); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("committed bytes %q, %v", got, err)
	}
}

// STO-W17 on the production ContentStore and writer: two writers deliver one
// digest at once. One aborts, fails a write or mismatches midway, and the
// other commits its bytes under the digest.
func TestWritersOfOneDigestKeepTheirOwnReservations(t *testing.T) {
	body := bytes.Repeat([]byte("two writers, one digest. "), 400)
	digest := named(body)
	size := int64(len(body))
	for _, failure := range []string{"abort", "mismatch", "expiry"} {
		t.Run(failure, func(t *testing.T) {
			k := newWriterCase(t, 1<<20)
			other := k.otherWriter(t)
			first, _ := k.c.Begin(strings.Repeat("a", 20), digest, size)
			second, _ := other.Begin(strings.Repeat("b", 20), digest, size)
			if first.Outcome.String() != "started" || second.Outcome.String() != "started" {
				t.Fatal(first, second)
			}
			// The second writer delivers everything while the first is midway.
			if r, _ := k.c.Append(first.Upload.Handle, 0, body[:MaxAppendBytes/8]); r.Outcome.String() != "accepted" {
				t.Fatal(r)
			}
			for offset := 0; offset < len(body); {
				end := min(offset+MaxAppendBytes, len(body))
				if r, _ := other.Append(second.Upload.Handle, int64(offset), body[offset:end]); r.Outcome.String() != "accepted" {
					t.Fatal(r)
				}
				offset = end
			}
			switch failure {
			case "abort":
				if r, _ := k.c.Abort(first.Upload.Handle); r.Outcome.String() != "aborted" {
					t.Fatal(r)
				}
			case "mismatch":
				tampered := append([]byte(nil), body...)
				tampered[len(tampered)-1] ^= 0xff
				k.put(t, first.Upload.Handle, tampered, MaxAppendBytes/8)
				if r, _ := k.c.Commit(first.Upload.Handle); r.Outcome.String() != "mismatch" {
					t.Fatal(r)
				}
			case "expiry":
				now := time.Now()
				k.w.mu.Lock()
				k.w.now = func() time.Time { return now.Add(IdleLifetime + time.Second) }
				k.w.mu.Unlock()
				k.w.sweep()
			}
			if r, _ := other.Commit(second.Upload.Handle); r.Outcome.String() != "committed" || r.Stored.Digest != digest {
				t.Fatal("the other writer's commit", r)
			}
			k.requireCommitted(t, digest, body)
			if names, _ := os.ReadDir(filepath.Join(k.root, "incoming")); len(names) != 0 {
				t.Fatal("reservations remain", len(names))
			}
		})
	}
}

// The later of two writers commits after the first: it acknowledges the
// committed object and leaves no reservation behind.
func TestSecondWriterOfACommittedDigestAcknowledgesIt(t *testing.T) {
	body := []byte("committed by whichever writer finishes first")
	digest := named(body)
	k := newWriterCase(t, 1<<20)
	other := k.otherWriter(t)
	first, _ := k.c.Begin(strings.Repeat("a", 20), digest, int64(len(body)))
	second, _ := other.Begin(strings.Repeat("b", 20), digest, int64(len(body)))
	k.put(t, first.Upload.Handle, body, 0)
	if r, _ := other.Append(second.Upload.Handle, 0, body); r.Outcome.String() != "accepted" {
		t.Fatal(r)
	}
	if r, _ := k.c.Commit(first.Upload.Handle); r.Outcome.String() != "committed" {
		t.Fatal(r)
	}
	if r, _ := other.Commit(second.Upload.Handle); r.Outcome.String() != "committed" {
		t.Fatal(r)
	}
	k.requireCommitted(t, digest, body)
	if names, _ := os.ReadDir(filepath.Join(k.root, "incoming")); len(names) != 0 {
		t.Fatal("reservations remain", len(names))
	}
}

// placeOnly is a provider offering Store, Local and Writable without
// Reserving, as a third-party provider written before STO-W17.
type placeOnly struct{ c *storage.ContentStore }

func (p placeOnly) Name() string                                 { return p.c.Name() }
func (p placeOnly) Find(d string) (storage.Ref, bool)            { return p.c.Find(d) }
func (p placeOnly) Place(d string, n int64) (storage.Ref, error) { return p.c.Place(d, n) }
func (p placeOnly) Path(r storage.Ref) string                    { return p.c.Path(r) }
func (p placeOnly) Commit(r storage.Ref) error                   { return p.c.Commit(r) }

// A provider without Reserving keeps the writer working on Place's shared
// location: an upload commits, and startup removes an unfinished upload's
// staging (STO-W9).
func TestWriterKeepsAPlaceOnlyProvider(t *testing.T) {
	for _, composed := range []bool{false, true} {
		t.Run(fmt.Sprint("composed=", composed), func(t *testing.T) { placeOnlyWriter(t, composed) })
	}
}

func placeOnlyWriter(t *testing.T, composed bool) {
	root := t.TempDir()
	content, err := storage.NewContentStore("place-only", root)
	if err != nil {
		t.Fatal(err)
	}
	var provider WritableStore = placeOnly{content}
	if composed {
		provider = storage.New(placeOnly{content})
	}
	allow := func(ctx context.Context, _ *identity.Peer, _ string) error { return ctx.Err() }
	records := filepath.Join(t.TempDir(), "records.json")
	open := func() writeReceiver {
		w, err := newWriters(provider, allow, 1<<20, casapi.BoundedFileStore{MaxBytes: MaxRecordFileBytes}, records, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(w.close)
		return writeReceiver{writers: w, scope: "account-program", ctx: context.Background()}
	}
	c := open()
	body := []byte("bytes through a provider that only places")
	digest := named(body)
	begun, _ := c.Begin(strings.Repeat("p", 20), digest, int64(len(body)))
	if begun.Outcome.String() != "started" {
		t.Fatal(begun)
	}
	if r, _ := c.Append(begun.Upload.Handle, 0, body); r.Outcome.String() != "accepted" {
		t.Fatal(r)
	}
	if r, _ := c.Commit(begun.Upload.Handle); r.Outcome.String() != "committed" {
		t.Fatal(r)
	}
	partial := []byte("an upload interrupted by a crash")
	partialDigest := named(partial)
	started, _ := c.Begin(strings.Repeat("q", 20), partialDigest, int64(len(partial)))
	if r, _ := c.Append(started.Upload.Handle, 0, partial[:5]); r.Outcome.String() != "accepted" {
		t.Fatal(r)
	}
	staged := filepath.Join(root, "incoming", "sha256-"+partialDigest[7:])
	if _, err := os.Stat(staged); err != nil {
		t.Fatal("the shared staging is missing", err)
	}
	c.writers.mu.Lock()
	for _, u := range c.writers.uploads {
		u.file.Close()
		u.file = nil
	}
	c.writers.mu.Unlock()
	open()
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatal("startup left an unfinished upload's staging", err)
	}
}

// STO-W9 over a Reserving provider: startup removes a crashed upload's own
// reservation, full size included, and leaves Place's shared location to the
// Place writer still delivering into it.
func TestWriterStartupDiscardsStoppedReservationsOnly(t *testing.T) {
	k := newWriterCase(t, 1<<20)
	body := []byte("every byte accepted, then the process crashed")
	digest := named(body)
	begun, _ := k.c.Begin(strings.Repeat("c", 20), digest, int64(len(body)))
	k.put(t, begun.Upload.Handle, body, 0)
	own := k.staging(digest)
	if info, err := os.Stat(own); err != nil || info.Size() != int64(len(body)) {
		t.Fatal("the full reservation is missing", err)
	}
	shared := filepath.Join(k.root, "incoming", "sha256-"+digest[7:])
	if err := os.WriteFile(shared, body[:7], 0o600); err != nil {
		t.Fatal(err)
	}
	k.restart(t, time.Now)
	if _, err := os.Stat(own); err != nil {
		t.Fatal("a live process's reservation was removed", err)
	}
	stopOwners(t, k.root)
	k.restart(t, time.Now)
	if _, err := os.Stat(own); !os.IsNotExist(err) {
		t.Fatal("startup left a crashed upload's full reservation", err)
	}
	if got, err := os.ReadFile(shared); err != nil || !bytes.Equal(got, body[:7]) {
		t.Fatal("startup touched the shared reservation", err)
	}
	if _, ok := k.store.ContentStore.Find(digest); ok {
		t.Fatal("startup published unverified bytes")
	}
}
