package modelpack

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// catalogueOf opens a catalogue in the bed's state with policy and path
// readers.
func (b *ingestBed) catalogueOf(t *testing.T, replace bool, readers func(string) bool) *Catalogue {
	t.Helper()
	policy := DefaultPackPolicy()
	policy.ReplacePlain = replace
	c, err := OpenCatalogue(CatalogueOptions{Context: t.Context(), Dir: filepath.Join(filepath.Dir(b.dir), "catalogue"), Policy: &policy, PathReaders: readers,
		Logf: func(format string, args ...any) { b.logs.WriteString(strings.TrimSpace(format) + "\n") }})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func noReaders(string) bool { return false }

// INF-MP16, rulings 2026-11-22 §2: a packed BF16 file is one catalogue entry
// bound to its decoded digest with two representations, the plain file and
// the admitted package, each with its own bytes digest. Loaders choose the
// package; one that reads by path chooses the plain file.
func TestCatalogueRecordsAPackedFileTwice(t *testing.T) {
	b := newIngestBed(t)
	c := b.catalogueOf(t, false, noReaders)
	data := bf16Model()
	f := b.proven(t, "model.safetensors", data)
	r := b.packer(t, func(o *PackerOptions) { o.Catalogue = c }).PackOnIngest(context.Background(), f)
	if r.Outcome != IngestPacked || len(r.Representations) != 2 {
		t.Fatalf("outcome %+v; log:\n%s", r, b.log())
	}
	e, ok := c.Lookup(f.Digest)
	if !ok || e.Object != f.Digest || e.Length != int64(len(data)) || e.PathReaders || len(e.Representations) != 2 {
		t.Fatalf("entry %+v (%v)", e, ok)
	}
	plain, archive := e.Representations[0], e.Representations[1]
	if plain.Kind != KindPlain || plain.Digest != f.Digest || plain.Size != int64(len(data)) || plain.Path != f.Path {
		t.Fatalf("plain %+v", plain)
	}
	if archive.Kind != KindArchive || archive.Digest == f.Digest || archive.Digest != fileDigest(t, r.Package) || archive.Path != r.Package ||
		archive.Entry != r.Admission.Entry || !slices.Contains(archive.Encodings, string(EncodingExpHuffmanV1)) && !slices.Contains(archive.Encodings, string(EncodingExpFixed3V1)) {
		t.Fatalf("archive %+v", archive)
	}
	if got, ok := c.Choose(b.adm, f.Digest, false); !ok || got.Kind != KindArchive {
		t.Fatalf("a loader chose %+v (%v)", got, ok)
	}
	if got, ok := c.Choose(b.adm, f.Digest, true); !ok || got.Kind != KindPlain {
		t.Fatalf("a path loader chose %+v (%v)", got, ok)
	}
	// An archive whose admission is gone is passed over.
	os.RemoveAll(b.adm.dir)
	if got, ok := c.Choose(b.adm, f.Digest, false); !ok || got.Kind != KindPlain {
		t.Fatalf("with no admission a loader chose %+v (%v)", got, ok)
	}
}

// INF-MP16, INF-MP2: a quantised GGUF stays plain: one representation, with
// OA's span record beside it.
func TestCatalogueRecordsAPlainGGUFOnce(t *testing.T) {
	b := newIngestBed(t)
	c := b.catalogueOf(t, true, noReaders)
	quant := ggufFile(ggufTensor{"blk.0.attn_q.weight", 8, []uint64{32, 64}, randomBytes(64*34, 80)},
		ggufTensor{"output_norm.weight", 0, []uint64{256}, randomBytes(1024, 81)})
	f := b.proven(t, "model-q8.gguf", quant)
	r := b.packer(t, func(o *PackerOptions) { o.Catalogue = c }).PackOnIngest(context.Background(), f)
	if r.Outcome != IngestPlain {
		t.Fatalf("outcome %+v", r)
	}
	e, ok := c.Lookup(f.Digest)
	if !ok || len(e.Representations) != 1 || e.Representations[0].Kind != KindPlain || e.Has(KindArchive) {
		t.Fatalf("entry %+v (%v)", e, ok)
	}
	if rec, ok := b.recs.Lookup(f.Digest); !ok || !slices.Equal(rec.Spans, spanSums(quant)) {
		t.Fatal("no span record beside the plain GGUF")
	}
}

// INF-MP16, rulings 2026-11-22 §2 "Which copy is kept": the plain file stays
// until a fill of the package is proven bit-exact, while the policy says a
// loader of OA's still reads plain files, and while an app reads the model
// by path. Once all three hold, the plain file is removed and the package is
// the one representation left, which loads and proves.
func TestCataloguePlainLeavesOnlyAfterAProvenFill(t *testing.T) {
	type setup struct {
		name         string
		replace      bool
		ingestReader bool
		pathReader   bool
		removed      bool
	}
	for _, s := range []setup{
		{name: "policy keeps plain files", replace: false},
		{name: "a path-reading app uses the model", replace: true, pathReader: true},
		{name: "replaced", replace: true, removed: true},
	} {
		t.Run(s.name, func(t *testing.T) {
			b := newIngestBed(t)
			c := b.catalogueOf(t, s.replace, func(string) bool { return s.pathReader })
			data := bf16Model()
			f := b.proven(t, "model.safetensors", data)
			r := b.packer(t, func(o *PackerOptions) { o.Catalogue = c }).PackOnIngest(context.Background(), f)
			if r.Outcome != IngestPacked {
				t.Fatalf("outcome %+v", r)
			}
			archive := r.Admission.Archive
			sec, err := FillAdmitted(context.Background(), b.adm, b.recs, archive, f.Digest, FillOptions{Workers: 2})
			if err != nil {
				t.Fatal(err)
			}
			defer sec.Close()
			// Before the proof nothing is removed, and an unproven fill is refused.
			if _, err := c.FillProven(archive, sec); err == nil {
				t.Fatal("an unproven fill was recorded as proven")
			}
			plainKept(t, f, data)
			if err := sec.Prove(context.Background()); err != nil {
				t.Fatal(err)
			}
			removed, err := c.FillProven(archive, sec)
			if err != nil {
				t.Fatal(err)
			}
			e, _ := c.Lookup(f.Digest)
			if !s.removed {
				if len(removed) != 0 || len(e.Representations) != 2 {
					t.Fatalf("removed %v, entry %+v", removed, e)
				}
				plainKept(t, f, data)
				return
			}
			if !slices.Equal(removed, []string{f.Path}) || len(e.Representations) != 1 || e.Representations[0].Kind != KindArchive || !e.Representations[0].FillProven {
				t.Fatalf("removed %v, entry %+v", removed, e)
			}
			if _, err := os.Stat(f.Path); !os.IsNotExist(err) {
				t.Fatalf("the plain file stands: %v", err)
			}
			got, ok := c.Choose(b.adm, f.Digest, false)
			if !ok || got.Kind != KindArchive {
				t.Fatalf("chose %+v (%v)", got, ok)
			}
			again, err := FillAdmitted(context.Background(), b.adm, b.recs, got.Digest, f.Digest, FillOptions{Workers: 2})
			if err != nil {
				t.Fatal(err)
			}
			defer again.Close()
			if err := again.Prove(context.Background()); err != nil || string(sectionBytes(t, again)) != string(data) {
				t.Fatalf("the package's fill after the plain file left: %v", err)
			}
		})
	}
}

// A plain file that holds another identity than the one recorded, or has a
// second name, is never removed.
func TestCatalogueKeepsAChangedOrLinkedPlainFile(t *testing.T) {
	for _, change := range []string{"replaced", "linked"} {
		t.Run(change, func(t *testing.T) {
			b := newIngestBed(t)
			c := b.catalogueOf(t, true, noReaders)
			data := bf16Model()
			f := b.proven(t, "model.safetensors", data)
			r := b.packer(t, func(o *PackerOptions) { o.Catalogue = c }).PackOnIngest(context.Background(), f)
			if r.Outcome != IngestPacked {
				t.Fatalf("outcome %+v", r)
			}
			switch change {
			case "replaced":
				if err := os.Remove(f.Path); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(f.Path, data, 0o600); err != nil {
					t.Fatal(err)
				}
			case "linked":
				if err := os.Link(f.Path, filepath.Join(b.models, "second-name.safetensors")); err != nil {
					t.Fatal(err)
				}
			}
			sec, err := FillAdmitted(context.Background(), b.adm, b.recs, r.Admission.Archive, f.Digest, FillOptions{Workers: 2})
			if err != nil {
				t.Fatal(err)
			}
			defer sec.Close()
			if err := sec.Prove(context.Background()); err != nil {
				t.Fatal(err)
			}
			if removed, err := c.FillProven(r.Admission.Archive, sec); err != nil || len(removed) != 0 {
				t.Fatalf("removed %v: %v", removed, err)
			}
			plainKept(t, f, data)
		})
	}
}

// INF-MP16, "Names of one file": a plain file the job service linked into
// Setup's folder has two names. With both recorded (RecordName), a proven
// fill removes both and the disk holds only the package. A third name the
// catalogue never recorded, and one name a path reader reads, keep every
// name.
func TestCatalogueRemovesEveryRecordedNameOfAFile(t *testing.T) {
	for _, c := range []struct {
		name    string
		third   bool
		readers func(setup string) func(string) bool
		removed bool
	}{
		{name: "both names recorded", removed: true},
		{name: "a name nobody recorded", third: true},
		{name: "one name read by path", readers: func(setup string) func(string) bool {
			return func(p string) bool { return strings.EqualFold(p, setup) }
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newIngestBed(t)
			setup := filepath.Join(t.TempDir(), "setup-name.safetensors")
			readers := noReaders
			if c.readers != nil {
				readers = c.readers(setup)
			}
			cat := b.catalogueOf(t, true, readers)
			data := bf16Model()
			f := b.proven(t, "model.safetensors", data)
			if err := os.Link(f.Path, setup); err != nil {
				t.Fatal(err)
			}
			r := b.packer(t, func(o *PackerOptions) { o.Catalogue = cat }).PackOnIngest(context.Background(), f)
			if r.Outcome != IngestPacked {
				t.Fatalf("outcome %+v", r)
			}
			objects, err := cat.RecordName(setup)
			if err != nil || !slices.Equal(objects, []string{f.Digest}) {
				t.Fatalf("recorded %v: %v", objects, err)
			}
			if c.third {
				if err := os.Link(f.Path, filepath.Join(t.TempDir(), "third.safetensors")); err != nil {
					t.Fatal(err)
				}
			}
			sec, err := FillAdmitted(context.Background(), b.adm, b.recs, r.Admission.Archive, f.Digest, FillOptions{Workers: 2})
			if err != nil {
				t.Fatal(err)
			}
			defer sec.Close()
			if err := sec.Prove(context.Background()); err != nil {
				t.Fatal(err)
			}
			removed, err := cat.FillProven(r.Admission.Archive, sec)
			if err != nil {
				t.Fatal(err)
			}
			if !c.removed {
				if len(removed) != 0 {
					t.Fatalf("removed %v; log:\n%s", removed, b.logs.String())
				}
				plainKept(t, f, data)
				if _, err := os.Stat(setup); err != nil {
					t.Fatalf("Setup's name is gone: %v", err)
				}
				return
			}
			if len(removed) != 2 {
				t.Fatalf("removed %v; log:\n%s", removed, b.logs.String())
			}
			for _, p := range []string{f.Path, setup} {
				if _, err := os.Lstat(p); !os.IsNotExist(err) {
					t.Fatalf("%s stands: %v", p, err)
				}
			}
			e, ok := cat.Lookup(f.Digest)
			if !ok || e.Has(KindPlain) || !e.Has(KindArchive) {
				t.Fatalf("entry %+v", e)
			}
		})
	}
}

// An entry that does not parse, or binds a plain representation to another
// digest, reads as none; the next pack records it again.
func TestCatalogueEntryOutOfBoundsReadsAsNone(t *testing.T) {
	b := newIngestBed(t)
	c := b.catalogueOf(t, false, noReaders)
	data := bf16Model()
	f := b.proven(t, "model.safetensors", data)
	p := b.packer(t, func(o *PackerOptions) { o.Catalogue = c })
	if r := p.PackOnIngest(context.Background(), f); r.Outcome != IngestPacked {
		t.Fatalf("outcome %+v", r)
	}
	path, _ := c.path(f.Digest)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	other := strings.Repeat("ab", 32)
	bad := strings.Replace(string(raw), `"kind":"plain","digest":"`+f.Digest, `"kind":"plain","digest":"sha256:`+other, 1)
	for _, text := range []string{bad, "{", `{"version":1,"object":"` + f.Digest + `","unknown":1}`} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if e, ok := c.Lookup(f.Digest); ok {
			t.Fatalf("%q read as %+v", text, e)
		}
	}
	if r := p.PackOnIngest(context.Background(), f); r.Outcome != IngestPacked {
		t.Fatalf("outcome %+v", r)
	}
	if e, ok := c.Lookup(f.Digest); !ok || len(e.Representations) != 2 {
		t.Fatalf("entry %+v (%v)", e, ok)
	}
}

// A package folder whose disk is near its floor defers the pack before a
// byte is written.
func TestPackOnIngestWaitsForSpace(t *testing.T) {
	b := newIngestBed(t)
	f := b.proven(t, "model.safetensors", bf16Model())
	var asked int64
	r := b.packer(t, func(o *PackerOptions) {
		o.CheckSpace = func(dir string, n int64) error {
			asked = n
			return os.ErrPermission
		}
	}).PackOnIngest(context.Background(), f)
	if r.Outcome != IngestDeferred || asked < int64(len(bf16Model())) || len(b.leftovers(t)) != 0 {
		t.Fatalf("outcome %+v, asked %d, left %v", r, asked, b.leftovers(t))
	}
}

// INF-MP16: once an app reads one copy of a model by path, the entry stays
// read by path. A copy OA packed earlier keeps its plain file after a proven
// fill, and a later pack of OA's copy builds no package.
func TestCataloguePathReadersAreSticky(t *testing.T) {
	b := newIngestBed(t)
	c := b.catalogueOf(t, true, noReaders)
	data := bf16Model()
	f := b.proven(t, "model.safetensors", data)
	p := b.packer(t, func(o *PackerOptions) { o.Catalogue = c })
	r := p.PackOnIngest(context.Background(), f)
	if r.Outcome != IngestPacked {
		t.Fatalf("outcome %+v", r)
	}
	app := filepath.Join(b.models, "app-copy.safetensors")
	if err := os.WriteFile(app, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.RecordPathRead(app, f.Digest, int64(len(data))); err != nil {
		t.Fatal(err)
	}
	if err := c.RecordPathRead(app, f.Digest, int64(len(data))+1); err == nil {
		t.Fatal("a path-read file of another size was recorded")
	}
	sec, err := FillAdmitted(context.Background(), b.adm, b.recs, r.Admission.Archive, f.Digest, FillOptions{Workers: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer sec.Close()
	if err := sec.Prove(context.Background()); err != nil {
		t.Fatal(err)
	}
	if removed, err := c.FillProven(r.Admission.Archive, sec); err != nil || len(removed) != 0 {
		t.Fatalf("removed %v: %v", removed, err)
	}
	plainKept(t, f, data)
	plainKept(t, IngestFile{Path: app}, data)
	// OA's own copy packed again now stays plain: the entry is read by path.
	again := p.PackOnIngest(context.Background(), f)
	if again.Outcome != IngestPlain {
		t.Fatalf("second pack %+v", again)
	}
	if e, ok := c.Lookup(f.Digest); !ok || !e.PathReaders {
		t.Fatalf("entry %+v (%v)", e, ok)
	}
}

// INF-MP16, "Which copy is kept": a catalogue that knows the admissions
// counts a proven archive only while a loader could choose it. A package
// whose admission is gone keeps the plain file, which stays the one OA
// loads.
func TestCatalogueKeepsThePlainFileOfAnUnadmittedPackage(t *testing.T) {
	b := newIngestBed(t)
	policy := DefaultPackPolicy()
	policy.ReplacePlain = true
	c, err := OpenCatalogue(CatalogueOptions{Context: t.Context(), Dir: filepath.Join(filepath.Dir(b.dir), "catalogue"), Policy: &policy,
		PathReaders: noReaders, Admissions: b.adm, Logf: func(format string, args ...any) { b.logs.WriteString(format + "\n") }})
	if err != nil {
		t.Fatal(err)
	}
	data := bf16Model()
	f := b.proven(t, "model.safetensors", data)
	r := b.packer(t, func(o *PackerOptions) { o.Catalogue = c }).PackOnIngest(context.Background(), f)
	if r.Outcome != IngestPacked {
		t.Fatalf("outcome %+v", r)
	}
	sec, err := FillAdmitted(context.Background(), b.adm, b.recs, r.Admission.Archive, f.Digest, FillOptions{Workers: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer sec.Close()
	if err := sec.Prove(context.Background()); err != nil {
		t.Fatal(err)
	}
	gone, err := filepath.Glob(filepath.Join(b.adm.dir, "*"))
	if err != nil || len(gone) == 0 {
		t.Fatalf("admissions %v: %v", gone, err)
	}
	for _, p := range gone {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	if removed, err := c.FillProven(r.Admission.Archive, sec); err != nil || len(removed) != 0 {
		t.Fatalf("removed %v: %v", removed, err)
	}
	plainKept(t, f, data)
}
