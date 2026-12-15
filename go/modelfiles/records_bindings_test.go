package modelfiles

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"slices"
	"testing"
)

// A record keeps one binding per file: two copies of a model each keep
// theirs, a file proven again replaces its own older one, and a record put
// without bindings, as a packer puts one, keeps them.
func TestASpanRecordKeepsOneBindingPerFile(t *testing.T) {
	records, err := OpenSpanRecords(filepath.Join(t.TempDir(), "spans"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("weights"))
	rec := SpanRecord{Digest: "sha256:" + hex.EncodeToString(sum[:]), Length: 7, Spans: []string{hex.EncodeToString(sum[:])}}
	put := func(bindings ...string) []string {
		t.Helper()
		r := rec
		r.Bindings = bindings
		if err := records.Put(t.Context(), r); err != nil {
			t.Fatal(err)
		}
		got, ok := records.Lookup(rec.Digest)
		if !ok {
			t.Fatal("the record does not read")
		}
		return got.Bindings
	}
	ollama, studio := "windows:01:aa:7:1:usn:5:9", "windows:01:bb:7:1:usn:6:9"
	put(ollama)
	if got := put(studio); !slices.Equal(got, []string{ollama, studio}) {
		t.Fatalf("two copies' bindings %q", got)
	}
	again := "windows:01:aa:7:2:usn:8:9"
	if got := put(again); !slices.Equal(got, []string{studio, again}) {
		t.Fatalf("a copy proven again left %q", got)
	}
	if got := put(); !slices.Equal(got, []string{studio, again}) {
		t.Fatalf("a record put without bindings left %q", got)
	}
	if r, _ := records.Lookup(rec.Digest); !r.Holds(studio) || r.Holds(ollama) || r.Holds("") {
		t.Fatalf("Holds of %q", r.Bindings)
	}
}
