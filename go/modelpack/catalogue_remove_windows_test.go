package modelpack

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

// STO-W16, INF-MP16 "Removal": the person's removal takes every file of a
// packed model, the plain file and its package, and its entry. A settle
// pass afterwards finds nothing to do, and a second removal answers
// os.ErrNotExist: the two never both delete one file.
func TestCatalogueRemoveTakesEveryFileOnce(t *testing.T) {
	b := newIngestBed(t)
	c := b.catalogueOf(t, true, noReaders)
	data := bf16Model()
	f := b.proven(t, "model.safetensors", data)
	r := b.packer(t, func(o *PackerOptions) { o.Catalogue = c }).PackOnIngest(context.Background(), f)
	if r.Outcome != IngestPacked {
		t.Fatalf("outcome %+v", r)
	}
	e, _ := c.Lookup(f.Digest)
	want := e.OnDisk()
	if want != int64(len(data))+e.Representations[1].Size {
		t.Fatalf("on disk %d for entry %+v", want, e)
	}
	entries, err := c.Entries()
	if err != nil || len(entries) != 1 || entries[0].Object != f.Digest {
		t.Fatalf("entries %+v (%v)", entries, err)
	}
	done, err := c.Remove(context.Background(), f.Digest, nil, nil)
	if err != nil || done.Bytes != want || len(done.Removed) != 2 {
		t.Fatalf("removal %+v (%v)", done, err)
	}
	for _, p := range []string{f.Path, r.Package} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s stands: %v", p, err)
		}
	}
	if _, ok := c.Lookup(f.Digest); ok {
		t.Fatal("the entry stands")
	}
	if removed, err := c.Settle(); err != nil || len(removed) != 0 {
		t.Fatalf("settle after removal: %v (%v)", removed, err)
	}
	if _, err := c.Remove(context.Background(), f.Digest, nil, nil); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("second removal: %v", err)
	}
}

// A model a path-reading app reads keeps every file, and the entry is
// unchanged.
func TestCatalogueRemoveRefusesAPathReadModel(t *testing.T) {
	b := newIngestBed(t)
	c := b.catalogueOf(t, true, func(string) bool { return true })
	data := bf16Model()
	f := b.proven(t, "model.safetensors", data)
	if r := b.packer(t, func(o *PackerOptions) { o.Catalogue = c }).PackOnIngest(context.Background(), f); r.Outcome != IngestPacked {
		t.Fatalf("outcome %+v", r)
	}
	before, _ := c.Lookup(f.Digest)
	if _, err := c.Remove(context.Background(), f.Digest, nil, nil); !errors.Is(err, ErrReadByPath) {
		t.Fatalf("removal: %v", err)
	}
	after, _ := c.Lookup(f.Digest)
	if len(after.Representations) != len(before.Representations) {
		t.Fatalf("entry changed: %+v", after)
	}
	plainKept(t, f, data)
}

// A plain file a loader holds open stops the removal before the package
// goes: the model stays loadable, and the entry keeps both.
func TestCatalogueRemoveStopsAtAnOpenFile(t *testing.T) {
	b := newIngestBed(t)
	c := b.catalogueOf(t, true, noReaders)
	data := bf16Model()
	f := b.proven(t, "model.safetensors", data)
	r := b.packer(t, func(o *PackerOptions) { o.Catalogue = c }).PackOnIngest(context.Background(), f)
	if r.Outcome != IngestPacked {
		t.Fatalf("outcome %+v", r)
	}
	open, err := os.Open(f.Path)
	if err != nil {
		t.Fatal(err)
	}
	done, err := c.Remove(context.Background(), f.Digest, nil, nil)
	open.Close()
	if !errors.Is(err, ErrHeldOpen) || len(done.Removed) != 0 {
		t.Fatalf("removal %+v (%v)", done, err)
	}
	e, ok := c.Lookup(f.Digest)
	if !ok || len(e.Representations) != 2 {
		t.Fatalf("entry %+v (%v)", e, ok)
	}
	if _, err := os.Stat(r.Package); err != nil {
		t.Fatalf("the package went: %v", err)
	}
}

// A removal whose entry changed since the caller's check removes nothing,
// and one that finds the catalogue held past its deadline answers in use
// without waiting on.
func TestCatalogueRemoveChecksUnderTheLockAndWaitsOnlyItsDeadline(t *testing.T) {
	b := newIngestBed(t)
	c := b.catalogueOf(t, true, noReaders)
	data := bf16Model()
	f := b.proven(t, "model.safetensors", data)
	if r := b.packer(t, func(o *PackerOptions) { o.Catalogue = c }).PackOnIngest(context.Background(), f); r.Outcome != IngestPacked {
		t.Fatalf("outcome %+v", r)
	}
	if _, err := c.Remove(context.Background(), f.Digest, func(CatalogueEntry) bool { return false }, nil); !errors.Is(err, ErrChanged) {
		t.Fatalf("a changed entry: %v", err)
	}
	plainKept(t, f, data)
	busy := errors.New("a lease holds the model")
	if _, err := c.Remove(context.Background(), f.Digest, nil, func() error { return busy }); !errors.Is(err, busy) {
		t.Fatalf("a model a lease holds: %v", err)
	}
	plainKept(t, f, data)
	unlock, err := c.lock()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err = c.Remove(ctx, f.Digest, nil, nil)
	unlock()
	if !errors.Is(err, ErrHeldOpen) {
		t.Fatalf("a held catalogue: %v", err)
	}
	plainKept(t, f, data)
	if _, err := c.Remove(context.Background(), f.Digest, func(e CatalogueEntry) bool { return e.Object == f.Digest }, func() error { return nil }); err != nil {
		t.Fatalf("the removal after the lock was released: %v", err)
	}
}
