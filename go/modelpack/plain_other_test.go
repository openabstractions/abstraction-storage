//go:build !windows

package modelpack

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/openabstractions/abstraction-storage/go/modelfiles"
)

// INF-MP16 ("A plain file that left") outside Windows: the package is
// decoded again into a new plain file of the object's bytes, linked into
// place only when complete, and recorded as read by path; a file standing
// at the path is never replaced. A region is refused off a local volume.
func TestRestorePlainOutsideWindows(t *testing.T) {
	root := filepath.Join(t.TempDir(), "models")
	f := Folders(root)
	recs, err := modelfiles.OpenSpanRecords(f.Spans)
	if err != nil {
		t.Fatal(err)
	}
	adm, err := OpenAdmissions(f.Admissions)
	if err != nil {
		t.Fatal(err)
	}
	c, err := OpenCatalogue(CatalogueOptions{Context: t.Context(), Dir: f.Catalogue, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	data := randomBytes(3<<20+777, 95)
	object := posixDigest(data)
	var buf bytes.Buffer
	if _, err := WriteZip(&buf, []ArchiveSource{{Path: "model.bin", Data: data}}, Rates{BF16: 15e9, F16: 15e9, Disk: 6.5e9}, nil); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	pack := filepath.Join(t.TempDir(), hex.EncodeToString(sum[:])+".oa.zip")
	if err := os.WriteFile(pack, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := Admit(context.Background(), adm, recs, pack, AdmitOptions{Object: object})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.RecordAdmitted(adm, recs, a.Archive, object); err != nil {
		t.Fatal(err)
	}
	l, err := OpenLoader(root, LoaderOptions{Context: t.Context(), Name: "test", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "model.bin")
	pinned, err := l.RestorePlain(context.Background(), object, path, int64(len(data)), "an engine")
	if err != nil {
		t.Fatal(err)
	}
	pinned.Close()
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("restored file differs (%v)", err)
	}
	if e, _ := c.Lookup(object); !e.PathReaders || !e.Has(KindPlain) {
		t.Fatalf("entry %+v", e)
	}
	if _, err := l.RestorePlain(context.Background(), object, path, int64(len(data)), "x"); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("restore over a standing file: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), restoreTemp+"*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
	if err := localVolume(nil, pack); err != nil {
		t.Fatalf("a local package refused: %v", err)
	}
}
