package modelpack

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A plain file a proof found other bytes in is marked damaged once: the
// entry reads it so after a reload, Choose passes it over, a second mark
// writes nothing, and a file OA's catalogue did not hold is recorded as
// read by path first, while OA's own file keeps the entry's say.
func TestAPlainFileIsMarkedDamagedOnce(t *testing.T) {
	dir := t.TempDir()
	c, err := OpenCatalogue(CatalogueOptions{Context: t.Context(), Dir: filepath.Join(dir, "catalogue"), KeepPlain: true, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	file := func(name, text string) (string, string) {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(text))
		return path, "sha256:" + hex.EncodeToString(sum[:])
	}
	mark := func(path, object string, size int64) CatalogueEntry {
		t.Helper()
		if err := c.MarkPlainDamaged(path, object, size); err != nil {
			t.Fatal(err)
		}
		e, ok := c.Lookup(object)
		if !ok {
			t.Fatal("the marked entry does not read")
		}
		if _, ok := c.Choose(nil, object, true); ok {
			t.Fatal("Choose took a damaged plain file")
		}
		return e
	}

	// OA's own download, recorded as a plain file nobody reads by path.
	own, object := file("own.gguf", "weights OA downloaded")
	f, err := os.Open(own)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := fileIdentity(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	size := int64(len("weights OA downloaded"))
	if err := c.record(object, size, false, Representation{Kind: KindPlain, Digest: object, Size: size, Path: own, Identity: identity}); err != nil {
		t.Fatal(err)
	}
	if e := mark(own, object, size); e.PathReaders || len(e.Representations) != 1 || !e.Representations[0].Damaged {
		t.Fatalf("OA's own file marked: %+v", e)
	}
	entryFile, err := c.path(object)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(entryFile)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	mark(own, object, size)
	if after, err := os.Stat(entryFile); err != nil || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("a second mark wrote the entry again (%v)", err)
	}

	// Another app's file, which the catalogue held no entry of.
	theirs, other := file("theirs.gguf", "weights another app placed")
	if e := mark(theirs, other, int64(len("weights another app placed"))); !e.PathReaders || len(e.Representations) != 1 || !e.Representations[0].Damaged {
		t.Fatalf("another app's file marked: %+v", e)
	}
}
