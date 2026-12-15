package modelfiles

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// olderRecordFile and olderLookup are the record reader of 0.9.0
// (5cb45882b3) and preview .4 (7641e3c4e0), as they read a record file.
type olderRecordFile struct {
	Version int   `json:"version"`
	Span    int64 `json:"span"`
	SpanRecord
}

func olderLookup(data []byte, digest string) (SpanRecord, bool) {
	var rf olderRecordFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&rf) != nil || rf.Version != 1 || rf.Span != ChunkSize || rf.Digest != digest || rf.SpanRecord.check() != nil {
		return SpanRecord{}, false
	}
	return rf.SpanRecord, true
}

func recordPath(dir, digest string) string {
	return filepath.Join(dir, strings.TrimPrefix(digest, "sha256:")+".json")
}

// A record carries a digest of its own contents: one changed character
// makes it no record, and the file is met for the first time.
func TestSpanRecordOwnDigestFails(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "records")
	r, err := OpenSpanRecords(dir)
	if err != nil {
		t.Fatal(err)
	}
	good := testRecord(ChunkSize + 1)
	good.Bindings = []string{"posix:1:2:3"}
	if err := r.Put(t.Context(), good); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Lookup(good.Digest); !ok {
		t.Fatal("a record just written is not read back")
	}
	data, err := os.ReadFile(recordPath(dir, good.Digest))
	if err != nil {
		t.Fatal(err)
	}
	span := good.Spans[1]
	flipped := span[:10] + string("0123456789abcdef"[(strings.IndexByte("0123456789abcdef", span[10])+1)%16]) + span[11:]
	body := strings.Replace(string(data), span, flipped, 1)
	if err := os.WriteFile(recordPath(dir, good.Digest), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Lookup(good.Digest); ok {
		t.Error("a record whose own digest fails was trusted")
	}
}

// A file proven once stays trusted across the format change: a version 1
// record that names its file is read as it is and gains its own digest
// when a proof writes it; one that names no file is no record.
func TestSpanRecordOlderFormat(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "records")
	r, err := OpenSpanRecords(dir)
	if err != nil {
		t.Fatal(err)
	}
	rec := testRecord(ChunkSize + 1)
	write := func(rec SpanRecord) {
		data, err := json.Marshal(olderRecordFile{Version: 1, Span: ChunkSize, SpanRecord: rec})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(recordPath(dir, rec.Digest), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(rec)
	if _, ok := r.Lookup(rec.Digest); ok {
		t.Error("an older record that names no file was trusted")
	}
	rec.Bindings = []string{"posix:1:2:3"}
	write(rec)
	got, ok := r.Lookup(rec.Digest)
	if !ok || !got.Holds("posix:1:2:3") {
		t.Fatalf("an older record that names its file was not read as it is: %+v %v", got, ok)
	}
	if data, _ := os.ReadFile(recordPath(dir, rec.Digest)); bytes.Contains(data, []byte(`"self"`)) {
		t.Error("a read added the record's own digest")
	}
	if err := r.Put(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(recordPath(dir, rec.Digest))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte(`"self"`)) {
		t.Error("a written record carries no digest of itself")
	}
	if _, ok := r.Lookup(rec.Digest); !ok {
		t.Error("the rewritten record is not read back")
	}
	// An older release reads the new format as no record, and so loads the
	// file the first-meeting way.
	if _, ok := olderLookup(data, rec.Digest); ok {
		t.Error("the reader of 0.9.0 and preview .4 trusted a record of the new format")
	}
}
