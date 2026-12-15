//go:build !windows

package modelpack

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// posixPlain writes a plain file and its representation as the catalogue
// records it.
func posixPlain(t *testing.T, dir, name string) Representation {
	t.Helper()
	p := filepath.Join(dir, name)
	data := []byte("plain bytes of " + name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := identityOf(p)
	if err != nil {
		t.Fatal(err)
	}
	return Representation{Kind: KindPlain, Digest: posixDigest(data), Size: int64(len(data)), Path: p, Identity: id}
}

// INF-MP16: outside Windows a plain file is removed relative to its open
// parent folder: a regular file of one name with the recorded size and
// identity leaves; a link in its place, a second name, another file and a
// parent folder that is a link all stay.
func TestRemovePlainRelativeToItsFolder(t *testing.T) {
	dir := t.TempDir()
	t.Run("removed", func(t *testing.T) {
		r := posixPlain(t, dir, "plain.safetensors")
		if err := removePlain(r, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(r.Path); !os.IsNotExist(err) {
			t.Fatalf("the file stands: %v", err)
		}
		if err := removePlain(r, 1); !os.IsNotExist(err) {
			t.Fatalf("a missing file: %v", err)
		}
	})
	t.Run("a link in its place", func(t *testing.T) {
		target := posixPlain(t, dir, "target.safetensors")
		r := target
		r.Path = filepath.Join(dir, "link.safetensors")
		if err := os.Symlink(target.Path, r.Path); err != nil {
			t.Fatal(err)
		}
		if err := removePlain(r, 1); err == nil {
			t.Fatal("a link was removed")
		}
		if _, err := os.Stat(target.Path); err != nil {
			t.Fatalf("the link's target is gone: %v", err)
		}
	})
	t.Run("a second name", func(t *testing.T) {
		r := posixPlain(t, dir, "linked.safetensors")
		if err := os.Link(r.Path, filepath.Join(dir, "second-name")); err != nil {
			t.Fatal(err)
		}
		id, _ := identityOf(r.Path)
		r.Identity = id
		if err := removePlain(r, 1); err == nil {
			t.Fatal("a file of two names was removed")
		}
	})
	t.Run("every name recorded", func(t *testing.T) {
		r := posixPlain(t, dir, "job-name.safetensors")
		second := r
		second.Path = filepath.Join(dir, "setup-name.safetensors")
		if err := os.Link(r.Path, second.Path); err != nil {
			t.Fatal(err)
		}
		id, _ := identityOf(r.Path)
		r.Identity, second.Identity = id, id
		if err := removePlain(second, 1); err == nil {
			t.Fatal("a name was removed while the file held another")
		}
		if err := removePlain(r, 2); err != nil {
			t.Fatal(err)
		}
		if err := removePlain(second, 1); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{r.Path, second.Path} {
			if _, err := os.Lstat(p); !os.IsNotExist(err) {
				t.Fatalf("%s stands: %v", p, err)
			}
		}
	})
	t.Run("another file", func(t *testing.T) {
		r := posixPlain(t, dir, "replaced.safetensors")
		if err := os.Remove(r.Path); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(r.Path, make([]byte, r.Size), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := removePlain(r, 1); err == nil {
			t.Fatal("another file was removed")
		}
	})
	t.Run("a parent folder that is a link", func(t *testing.T) {
		real := filepath.Join(dir, "real")
		if err := os.Mkdir(real, 0o700); err != nil {
			t.Fatal(err)
		}
		r := posixPlain(t, real, "inner.safetensors")
		alias := filepath.Join(dir, "alias")
		if err := os.Symlink(real, alias); err != nil {
			t.Fatal(err)
		}
		r.Path = filepath.Join(alias, "inner.safetensors")
		if err := removePlain(r, 1); err == nil {
			t.Fatal("a file was removed through a linked folder")
		}
		if _, err := os.Stat(filepath.Join(real, "inner.safetensors")); err != nil {
			t.Fatalf("the file is gone: %v", err)
		}
	})
}

// INF-MP16: the folder lock serialises writers in two catalogues over one
// folder, as two processes hold it.
func TestCatalogueLockOutsideWindows(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "catalogue")
	a, err := OpenCatalogue(CatalogueOptions{Context: t.Context(), Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	b, err := OpenCatalogue(CatalogueOptions{Context: t.Context(), Dir: dir, KeepPlain: true})
	if err != nil {
		t.Fatal(err)
	}
	files := t.TempDir()
	data := []byte("one object")
	object := posixDigest(data)
	const n = 12
	var wg sync.WaitGroup
	for i := range n {
		c := a
		if i%2 == 1 {
			c = b
		}
		p := filepath.Join(files, string(rune('a'+i)))
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			if err := c.RecordPathRead(p, object, int64(len(data))); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	e, ok := a.Lookup(object)
	if !ok || !e.PathReaders || len(e.Representations) != n {
		t.Fatalf("%d representations, want %d", len(e.Representations), n)
	}
}

func posixDigest(b []byte) string {
	d := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(d[:])
}
