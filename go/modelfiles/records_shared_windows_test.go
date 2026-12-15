package modelfiles

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

// Two span record stores on one folder stand for residencyd and the
// runtime: one writes a record again and again while the other reads it in
// a loop. No write fails, and every read finds the whole record.
func TestASpanRecordReadWhileItIsWrittenIsNeverMissing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spans")
	writer, err := OpenSpanRecords(dir)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := OpenSpanRecords(dir)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("weights whose record is read while written")
	sum := sha256.Sum256(body)
	rec := SpanRecord{Digest: "sha256:" + hex.EncodeToString(sum[:]), Length: int64(len(body)), Spans: []string{hex.EncodeToString(sum[:])}}
	put := func(i int) error {
		rec.Bindings = []string{fmt.Sprintf("posix:1:%d:3", i)}
		return writer.Put(t.Context(), rec)
	}
	if err := put(0); err != nil {
		t.Fatal(err)
	}
	var stop atomic.Bool
	var missing atomic.Int64
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for !stop.Load() {
				if _, ok := reader.Lookup(rec.Digest); !ok {
					missing.Add(1)
				}
			}
		})
	}
	for i := 1; i <= 300; i++ {
		if err := put(i); err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("write %d: %v", i, err)
		}
	}
	stop.Store(true)
	wg.Wait()
	if n := missing.Load(); n != 0 {
		t.Fatalf("%d reads found no record", n)
	}
}
