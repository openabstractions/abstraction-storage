package modelpack

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

// Two catalogues on one folder stand for the runtime and residencyd: one
// writes an entry again and again while the other reads it in a loop. No
// write fails, and every read finds the whole entry.
func TestACatalogueEntryReadWhileItIsWrittenIsNeverMissing(t *testing.T) {
	dir := t.TempDir()
	writer, err := OpenCatalogue(CatalogueOptions{Context: t.Context(), Dir: filepath.Join(dir, "catalogue"), KeepPlain: true, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := OpenCatalogue(CatalogueOptions{Context: t.Context(), Dir: filepath.Join(dir, "catalogue"), KeepPlain: true, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	text := []byte("model weights read while written")
	sum := sha256.Sum256(text)
	object := "sha256:" + hex.EncodeToString(sum[:])
	plain := filepath.Join(dir, "model.gguf")
	if err := os.WriteFile(plain, text, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writer.RecordPlain(plain, object, int64(len(text))); err != nil {
		t.Fatal(err)
	}
	var stop atomic.Bool
	var missing atomic.Int64
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for !stop.Load() {
				if _, ok := reader.Lookup(object); !ok {
					missing.Add(1)
				}
			}
		})
	}
	for i := range 300 {
		var err error
		if i%2 == 0 {
			err = writer.MarkPlainDamaged(plain, object, int64(len(text)))
		} else {
			err = writer.RecordPlain(plain, object, int64(len(text)))
		}
		if err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("write %d: %v", i, err)
		}
	}
	stop.Store(true)
	wg.Wait()
	if n := missing.Load(); n != 0 {
		t.Fatalf("%d reads found no entry", n)
	}
}
