package modelpack

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/openabstractions/abstraction-storage/go/modelfiles"
)

// With a model store, the lender's records are the store's, and a record
// an earlier build wrote into the lender's state folder reaches the store.
// Without one, the state folder's records are the lender's.
func TestOpenLenderRecordsUsesTheStoresSpans(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	old, err := modelfiles.OpenSpanRecords(filepath.Join(state, "spans"))
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("weights proven by an earlier build")
	sum := sha256.Sum256(body)
	spans := sha256.Sum256(body)
	rec := modelfiles.SpanRecord{Digest: "sha256:" + hex.EncodeToString(sum[:]), Length: int64(len(body)),
		Spans: []string{hex.EncodeToString(spans[:])}, Bindings: []string{"posix:1:2:3"}}
	if err := old.Put(t.Context(), rec); err != nil {
		t.Fatal(err)
	}
	if got, err := OpenLenderRecords(t.Context(), "", state, t.Logf); err != nil {
		t.Fatal(err)
	} else if _, ok := got.Lookup(rec.Digest); !ok {
		t.Fatal("without a store the state folder's record is not read")
	}
	// A lender that starts before the store's owner made its folders
	// still uses the store's spans folder.
	records, err := OpenLenderRecords(t.Context(), root, state, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if d, ok := t.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, d)
		defer cancel()
	}
	store, err := modelfiles.OpenSpanRecords(Folders(root).Spans)
	if err != nil {
		t.Fatal(err)
	}
	for {
		if got, ok := store.Lookup(rec.Digest); ok && got.Holds("posix:1:2:3") {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("the earlier record never reached the store's spans folder")
		}
		runtime.Gosched()
	}
	if _, ok := records.Lookup(rec.Digest); !ok {
		t.Fatal("the lender's records do not read the store's")
	}
}

// A record the store holds stays as it is: a state folder's older record
// of the same object, with another binding, is not copied over it.
func TestAStoreRecordKeepsItsBindingOverAnOlderStateRecord(t *testing.T) {
	state, store := t.TempDir(), t.TempDir()
	old, err := modelfiles.OpenSpanRecords(filepath.Join(state, "spans"))
	if err != nil {
		t.Fatal(err)
	}
	into, err := modelfiles.OpenSpanRecords(filepath.Join(store, "spans"))
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("weights proven twice")
	sum := sha256.Sum256(body)
	rec := modelfiles.SpanRecord{Digest: "sha256:" + hex.EncodeToString(sum[:]), Length: int64(len(body)),
		Spans: []string{hex.EncodeToString(sum[:])}, Bindings: []string{"posix:1:2:3"}}
	if err := old.Put(t.Context(), rec); err != nil {
		t.Fatal(err)
	}
	rec.Bindings = []string{"posix:1:2:4"}
	if err := into.Put(t.Context(), rec); err != nil {
		t.Fatal(err)
	}
	adoptSpanRecords(t.Context(), filepath.Join(state, "spans"), into, t.Logf)
	got, ok := into.Lookup(rec.Digest)
	if !ok || !got.Holds("posix:1:2:4") || got.Holds("posix:1:2:3") {
		t.Fatalf("the store's record after the copy = %+v, %v; want its own binding alone", got, ok)
	}
}
