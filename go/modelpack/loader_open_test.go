package modelpack

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openabstractions/abstraction-storage/go/modelfiles"
)

// INF-MP13, INF-MP16 ("Listing"): opening the model store from another
// process, as Setup does to count packaged picture files and a provider
// host does at its start, leaves the admission and span record the
// runtime's packer is writing at that moment. The store opens with them
// held open, its packages list, and only a killed writer's older files
// leave.
func TestOpenLoaderLeavesFilesAnotherWriterIsWriting(t *testing.T) {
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
	data := randomBytes(1<<20+333, 41)
	sum := sha256.Sum256(data)
	object := "sha256:" + hex.EncodeToString(sum[:])
	var buf bytes.Buffer
	if _, err := WriteZip(&buf, []ArchiveSource{{Path: "model.bin", Data: data}}, Rates{BF16: 15e9, F16: 15e9, Disk: 6.5e9}, nil); err != nil {
		t.Fatal(err)
	}
	packSum := sha256.Sum256(buf.Bytes())
	pack := filepath.Join(t.TempDir(), hex.EncodeToString(packSum[:])+".oa.zip")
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

	// The packer writes an admission and a span record now, each through a
	// handle it still holds; a killed writer left one of each an hour ago.
	var writing, killed []string
	for _, w := range []struct{ dir, prefix string }{{f.Admissions, admissionTemp}, {f.Spans, ".record-"}} {
		live, err := os.CreateTemp(w.dir, w.prefix+"*")
		if err != nil {
			t.Fatal(err)
		}
		defer live.Close()
		if _, err := live.WriteString(`{"version":1,`); err != nil {
			t.Fatal(err)
		}
		writing = append(writing, live.Name())
		old := filepath.Join(w.dir, w.prefix+"killed")
		if err := os.WriteFile(old, []byte(`{"version":1,`), 0o600); err != nil {
			t.Fatal(err)
		}
		then := time.Now().Add(-2 * staleAdmissionAge)
		if err := os.Chtimes(old, then, then); err != nil {
			t.Fatal(err)
		}
		killed = append(killed, old)
	}

	l, err := OpenLoader(root, LoaderOptions{Context: t.Context(), Name: "setup", Logf: t.Logf})
	if err != nil {
		t.Fatalf("the store did not open while its writer wrote: %v", err)
	}
	// The package reads; no loader proved a fill of it yet, so it lists
	// nothing (INF-MP16, "Listing").
	if r, ok := l.Package(object); !ok || r.Digest != a.Archive {
		t.Fatalf("package %+v (%v)", r, ok)
	}
	if got, err := l.Packaged(); err != nil || len(got) != 0 {
		t.Fatalf("packaged %v (%v) before a proven fill", got, err)
	}
	for _, p := range writing {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("the file being written left: %v", err)
		}
	}
	for _, p := range killed {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("a killed writer's file %s stays: %v", p, err)
		}
	}
}

// provenFill is a section a loader filled and proved bit-exact (FillProven).
type provenFill string

func (s provenFill) Proven() bool   { return true }
func (s provenFill) Digest() string { return string(s) }

// INF-MP16 ("Listing", "Which copy is kept"): the settle pass removes a
// plain file once any archive of its object is fill-proven, so the listing
// counts that proof even when Choose answers another, unproven package
// first, such as one packed again in place of a damaged package. A package
// no loader proved still lists nothing.
func TestPackagedCountsAProvenArchiveChooseAnswersSecond(t *testing.T) {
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
	c, err := OpenCatalogue(CatalogueOptions{Context: t.Context(), Dir: f.Catalogue, KeepPlain: true, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	data := randomBytes(1<<20+333, 42)
	sum := sha256.Sum256(data)
	object := "sha256:" + hex.EncodeToString(sum[:])
	var archives []string
	for _, name := range []string{"first.bin", "second.bin"} {
		var buf bytes.Buffer
		if _, err := WriteZip(&buf, []ArchiveSource{{Path: name, Data: data}}, Rates{BF16: 15e9, F16: 15e9, Disk: 6.5e9}, nil); err != nil {
			t.Fatal(err)
		}
		packSum := sha256.Sum256(buf.Bytes())
		pack := filepath.Join(t.TempDir(), hex.EncodeToString(packSum[:])+".oa.zip")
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
		archives = append(archives, a.Archive)
	}
	if r, ok := c.Choose(adm, object, false); !ok || r.Digest != archives[0] {
		t.Fatalf("a loader chose %+v (%v), want the first package", r, ok)
	}
	if got, err := c.Packaged(adm); err != nil || len(got) != 0 {
		t.Fatalf("packaged %v (%v) before a proven fill", got, err)
	}
	if _, err := c.FillProven(archives[1], provenFill(object)); err != nil {
		t.Fatal(err)
	}
	if got, err := c.Packaged(adm); err != nil || len(got) != 1 || got[0] != object {
		t.Fatalf("packaged %v (%v), want %s by its second package's proof", got, err, object)
	}
	if err := c.MarkDamaged(archives[1], object); err != nil {
		t.Fatal(err)
	}
	if got, err := c.Packaged(adm); err != nil || len(got) != 0 {
		t.Fatalf("packaged %v (%v) once the proven package is damaged", got, err)
	}
}

// INF-MP16: only a missing catalogue is ErrNoStore.
func TestOpenLoaderDistinguishesMissingCatalogueFromWrongType(t *testing.T) {
	root := t.TempDir()
	if _, err := OpenLoader(root, LoaderOptions{Context: t.Context(), Logf: t.Logf}); !errors.Is(err, ErrNoStore) {
		t.Fatalf("absent catalogue: %v", err)
	}
	if err := os.WriteFile(Folders(root).Catalogue, []byte("not a catalogue folder"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenLoader(root, LoaderOptions{Context: t.Context(), Logf: t.Logf}); err == nil || errors.Is(err, ErrNoStore) {
		t.Fatalf("malformed catalogue was treated as absent: %v", err)
	}
}
