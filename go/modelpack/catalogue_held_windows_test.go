package modelpack

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// While another program holds a catalogue entry without delete sharing, a
// writer of that entry waits for the catalogue owner's end. Meanwhile the
// entry and another one read, and the list answers.
func TestACatalogueReadsWhileAWriterWaitsForAHeldEntry(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c, err := OpenCatalogue(CatalogueOptions{Context: ctx, Dir: filepath.Join(dir, "catalogue"), KeepPlain: true, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	plain := func(name string) (string, string, int64) {
		text := []byte("model weights " + name)
		sum := sha256.Sum256(text)
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, text, 0o600); err != nil {
			t.Fatal(err)
		}
		object := "sha256:" + hex.EncodeToString(sum[:])
		if err := c.RecordPlain(path, object, int64(len(text))); err != nil {
			t.Fatal(err)
		}
		return path, object, int64(len(text))
	}
	heldPath, held, heldSize := plain("held.gguf")
	_, other, _ := plain("other.gguf")
	entry := filepath.Join(dir, "catalogue", strings.TrimPrefix(held, "sha256:")+".json")
	holder, err := os.Open(entry)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()

	done := make(chan error, 1)
	go func() { done <- c.MarkPlainDamaged(heldPath, held, heldSize) }()
	for {
		select {
		case err := <-done:
			t.Fatalf("the writer returned while the entry was held: %v", err)
		default:
		}
		if temps, _ := filepath.Glob(filepath.Join(dir, "catalogue", catalogueTemp+"*")); len(temps) > 0 {
			break
		}
		if t.Context().Err() != nil {
			t.Fatal("the writer never started its write")
		}
	}
	if _, ok := c.Lookup(held); !ok {
		t.Fatal("the held entry did not read while a writer waited")
	}
	if _, ok := c.Lookup(other); !ok {
		t.Fatal("another entry did not read while a writer waited")
	}
	if entries, err := c.Entries(); err != nil || len(entries) != 2 {
		t.Fatalf("the list answered %d entries, %v while a writer waited; want 2", len(entries), err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), entry) {
		t.Fatalf("the writer answered %v; want the owner's end naming %s", err, entry)
	}
}
