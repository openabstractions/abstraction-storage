package modelpack

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	digestfmt "github.com/openabstractions/abstraction-storage/go/digest"
	"github.com/openabstractions/abstraction-storage/go/modelfiles"
	"golang.org/x/sys/windows"
)

func admissions(t *testing.T) *Admissions {
	t.Helper()
	a, err := OpenAdmissions(filepath.Join(t.TempDir(), "admissions"))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func fileDigest(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return digestOf(b)
}

// writeInPlace rewrites path with b, keeping the file's ID and its
// last-write time, as a program of the person's account can.
func writeInPlace(t *testing.T, path string, b []byte) {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, time.Time{}, st.ModTime()); err != nil {
		t.Fatal(err)
	}
}

// INF-MP13, INF-MS10, ruling 2026-11-22 §2: a package OA has no record of
// is admitted by one whole decode; the load then decodes and lends at once,
// unproven, and the background proof makes it proven.
func TestAdmitThenLoadWithoutAHash(t *testing.T) {
	f := newFixture(t, nil)
	recs, adm := records(t), admissions(t)
	got, err := Admit(context.Background(), adm, recs, f.pack, AdmitOptions{Object: f.digest, Workers: 4})
	if err != nil {
		t.Fatal(err)
	}
	archive := fileDigest(t, f.pack)
	if got.How != AdmittedDecoded || got.Archive != archive || got.Object != f.digest || got.Entry != "model.safetensors"+unitsSuffix ||
		got.Path != f.pack || got.Identity == "" {
		t.Fatalf("admission %+v", got)
	}
	rec, ok := recs.Lookup(f.digest)
	if !ok || !slices.Equal(rec.Spans, f.index.Spans) {
		t.Fatal("admission recorded no span record of the object")
	}
	// The record names the package as the admission decoded it.
	if binding, err := pathBinding(f.pack); err != nil || !rec.Holds(binding) {
		t.Fatalf("the record names %v, not the package's %q (%v)", rec.Bindings, binding, err)
	}
	if a, ok := adm.Lookup(archive, f.digest); !ok || a != got {
		t.Fatalf("admission lookup %+v (%v)", a, ok)
	}
	var rel releases
	s, err := FillAdmitted(context.Background(), adm, recs, archive, f.digest, FillOptions{Workers: 4, Release: rel.release})
	if err != nil {
		t.Fatal(err)
	}
	if s.Proven() || s.Digest() != f.digest || !slices.Equal(s.ChunkDigests(), f.index.Spans) {
		t.Fatalf("admitted fill: proven %v, %s %v", s.Proven(), s.Digest(), s.ChunkDigests())
	}
	if err := s.Prove(context.Background()); err != nil || !s.Proven() {
		t.Fatalf("Prove: %v, proven %v", err, s.Proven())
	}
	// sectionBytes's loan is the section's last: its end frees it.
	if !bytes.Equal(sectionBytes(t, s), f.src) {
		t.Fatal("the admitted section differs from the object")
	}
	if rel.n.Load() != 1 {
		t.Fatalf("release called %d times", rel.n.Load())
	}
}

// INF-MP13, INF-MS10: a package whose bytes match the digest the catalogue
// vouches for is admitted without a decode and writes no span record; its
// first proof hashes the whole object and writes it. Other bytes are
// refused before the archive is parsed and leave nothing behind.
func TestAdmitVouchedPackage(t *testing.T) {
	f := newFixture(t, nil)
	recs, adm := records(t), admissions(t)
	archive := fileDigest(t, f.pack)
	other := digestOf([]byte("another package"))
	if _, err := Admit(context.Background(), adm, recs, f.pack, AdmitOptions{Object: f.digest, Archive: other}); !errors.Is(err, modelfiles.ErrDigest) || !strings.Contains(err.Error(), "vouches") {
		t.Fatalf("other bytes: %v", err)
	}
	if _, ok := adm.Lookup(other, f.digest); ok {
		t.Fatal("a refused admission left an admission")
	}
	got, err := Admit(context.Background(), adm, recs, f.pack, AdmitOptions{Object: f.digest, Archive: archive})
	if err != nil || got.How != AdmittedVouched {
		t.Fatalf("vouched: %+v, %v", got, err)
	}
	if _, ok := recs.Lookup(f.digest); ok {
		t.Fatal("a vouched admission wrote a span record")
	}
	s, err := FillAdmitted(context.Background(), adm, recs, archive, f.digest, FillOptions{Workers: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Prove(context.Background()); err != nil || !s.Proven() {
		t.Fatalf("Prove: %v", err)
	}
	if rec, ok := recs.Lookup(f.digest); !ok || !slices.Equal(rec.Spans, f.index.Spans) {
		t.Fatal("the first proof wrote no span record")
	}
}

// INF-MP13, INF-MS10: a vouched package whose index claims the object with
// spans of other bytes loads, and its first proof refuses it by the whole
// hash: the section is damaged and OA's span record is never written.
func TestVouchedForgeryFailsTheFirstProof(t *testing.T) {
	f := newFixture(t, nil)
	recs, adm := records(t), admissions(t)
	path := forged(t, f)
	archive := fileDigest(t, path)
	if _, err := Admit(context.Background(), adm, recs, path, AdmitOptions{Object: f.digest, Archive: archive}); err != nil {
		t.Fatal(err)
	}
	s, err := FillAdmitted(context.Background(), adm, recs, archive, f.digest, FillOptions{Workers: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Prove(context.Background()); !errors.Is(err, modelfiles.ErrDigest) || !s.Damaged() {
		t.Fatalf("Prove: %v, damaged %v", err, s.Damaged())
	}
	if _, ok := recs.Lookup(f.digest); ok {
		t.Fatal("a forged package wrote OA's span record")
	}
	// A genuine plain fill of the object is still proven whole.
	plain, err := recs.Fill(context.Background(), modelfiles.Extent{Path: f.file, Packed: int64(len(f.src)), Length: int64(len(f.src)), Method: 0}, f.digest, nil)
	if err != nil {
		t.Fatalf("the genuine file after a forged package: %v", err)
	}
	plain.Close()
}

// INF-MP13: a forged pack, its index claiming the object with spans of
// other bytes, fails the admission's whole decode and leaves no record.
func TestAdmitRefusesAForgedPack(t *testing.T) {
	f := newFixture(t, nil)
	recs, adm := records(t), admissions(t)
	path := forged(t, f)
	if _, err := Admit(context.Background(), adm, recs, path, AdmitOptions{Object: f.digest}); !errors.Is(err, modelfiles.ErrDigest) {
		t.Fatalf("forged pack: %v", err)
	}
	if _, ok := recs.Lookup(f.digest); ok {
		t.Fatal("a refused admission left a span record")
	}
	if _, ok := adm.Lookup(fileDigest(t, path), f.digest); ok {
		t.Fatal("a refused admission left an admission")
	}
	if _, err := Admit(context.Background(), adm, recs, f.pack, AdmitOptions{Object: digestOf([]byte("x"))}); !errors.Is(err, modelfiles.ErrDigest) || !strings.Contains(err.Error(), "holds no object") {
		t.Fatalf("another object: %v", err)
	}
}

// INF-MP13: once OA holds the object's span record, an index whose spans
// differ is refused at admission, even when the catalogue vouches for the
// package's bytes.
func TestAdmitRefusesAnIndexAgainstTheRecord(t *testing.T) {
	recs, adm := records(t), admissions(t)
	f := newFixture(t, recs)
	path := forged(t, f)
	_, err := Admit(context.Background(), adm, recs, path, AdmitOptions{Object: f.digest, Archive: fileDigest(t, path)})
	if !errors.Is(err, modelfiles.ErrDigest) || !strings.Contains(err.Error(), "OA's record") {
		t.Fatalf("forged index against the record: %v", err)
	}
}

func TestAdmittedOpenPreservesNativeReadCause(t *testing.T) {
	f := newFixture(t, nil)
	recs, adm := records(t), admissions(t)
	rec, err := Admit(context.Background(), adm, recs, f.pack, AdmitOptions{Object: f.digest})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		open func(string) (*os.File, error)
		want error
	}{
		{"open", func(path string) (*os.File, error) {
			return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrPermission}
		}, os.ErrPermission},
		{"stat", func(path string) (*os.File, error) {
			file, err := os.Open(path)
			if err != nil {
				return nil, err
			}
			return file, file.Close()
		}, windows.ERROR_INVALID_HANDLE},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, file, err := admittedOpen(adm, recs, rec.Archive, rec.Object, tc.open)
			if file != nil {
				file.Close()
				t.Fatal("an unreadable archive returned a file handle")
			}
			if !errors.Is(err, ErrNotAdmitted) || !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want the admission refusal and %v", err, tc.want)
			}
		})
	}
}

// INF-MP13: a load needs the admission and the admitted file: a replaced
// or rewritten file and an index changed in place are refused before a
// section exists, with release called once. A lost span record is repaired
// by the load's first proof.
func TestFillAdmittedNeedsTheAdmittedArchive(t *testing.T) {
	f := newFixture(t, nil)
	recs, adm := records(t), admissions(t)
	archive := fileDigest(t, f.pack)
	var rel releases
	if _, err := FillAdmitted(context.Background(), adm, recs, archive, f.digest, FillOptions{Release: rel.release}); !errors.Is(err, ErrNotAdmitted) || rel.n.Load() != 1 {
		t.Fatalf("not admitted: %v, release %d", err, rel.n.Load())
	}
	if _, err := Admit(context.Background(), adm, recs, f.pack, AdmitOptions{Object: f.digest}); err != nil {
		t.Fatal(err)
	}
	genuine, err := os.ReadFile(f.pack)
	if err != nil {
		t.Fatal(err)
	}
	// The same units under an index with one tensor renamed.
	parts, entries := archiveParts(t, f.pack)
	parts.Files[0].TensorTable[0].Name = "renamed"
	edited, err := os.ReadFile(assemble(t, parts, entries))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		write func()
	}{
		{"rewritten", func() {
			if err := os.WriteFile(f.pack, genuine, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"replaced", func() {
			next := f.pack + ".new"
			if err := os.WriteFile(next, genuine, 0o600); err != nil {
				t.Fatal(err)
			}
			st, _ := os.Stat(f.pack)
			os.Chtimes(next, time.Time{}, st.ModTime())
			if err := os.Rename(next, f.pack); err != nil {
				t.Fatal(err)
			}
		}},
		{"index changed in place", func() { writeInPlace(t, f.pack, edited) }},
	} {
		if _, err := Admit(context.Background(), adm, recs, f.pack, AdmitOptions{Object: f.digest}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond) // a write time the file system can tell apart
		c.write()
		rel.n.Store(0)
		if _, err := FillAdmitted(context.Background(), adm, recs, archive, f.digest, FillOptions{Release: rel.release}); !errors.Is(err, ErrNotAdmitted) || rel.n.Load() != 1 {
			t.Fatalf("%s: %v, release %d", c.name, err, rel.n.Load())
		}
		if err := os.WriteFile(f.pack, genuine, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Admit(context.Background(), adm, recs, f.pack, AdmitOptions{Object: f.digest}); err != nil {
		t.Fatal(err)
	}
	fresh := records(t)
	s, err := FillAdmitted(context.Background(), adm, fresh, archive, f.digest, FillOptions{})
	if err != nil {
		t.Fatalf("no span record: %v", err)
	}
	defer s.Close()
	if err := s.Prove(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := fresh.Lookup(f.digest); !ok {
		t.Fatal("the proof did not repair the span record")
	}
}

// Ruling 2026-11-22 §2, A4 as amended: a load hashes nothing. Unit bytes
// changed in place after admission, the file's ID, write time, size and
// index unchanged, load and lend; the background proof finds them, marks
// the section damaged, and the damaged section lends nothing more.
func TestLoadTrustsTheAdmissionAndTheProofFindsDamage(t *testing.T) {
	f := newFixture(t, nil)
	recs, adm := records(t), admissions(t)
	got, err := Admit(context.Background(), adm, recs, f.pack, AdmitOptions{Object: f.digest})
	if err != nil {
		t.Fatal(err)
	}
	read, err := ReadZip(f.pack)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(f.index.Chunks, func(c ChunkEntry) bool { return c.Encoding == EncodingStored })
	if i < 0 {
		t.Fatal("no stored unit")
	}
	b, err := os.ReadFile(f.pack)
	if err != nil {
		t.Fatal(err)
	}
	b[read.Files[0].Extent.Offset+f.index.Chunks[i].PackedOffset] ^= 0xff
	writeInPlace(t, f.pack, b)
	s, err := FillAdmitted(context.Background(), adm, recs, got.Archive, f.digest, FillOptions{Workers: 4})
	if err != nil {
		t.Fatalf("the load hashed the bytes: %v", err)
	}
	defer s.Close()
	loan, err := s.Lend()
	if err != nil {
		t.Fatal(err)
	}
	defer loan.End()
	err = s.Prove(context.Background())
	if !errors.Is(err, modelfiles.ErrDigest) || !s.Damaged() || s.Proven() {
		t.Fatalf("Prove: %v, damaged %v, proven %v", err, s.Damaged(), s.Proven())
	}
	if _, err := s.Lend(); !errors.Is(err, modelfiles.ErrDamaged) {
		t.Fatalf("a damaged section lent: %v", err)
	}
	if err := s.Prove(context.Background()); !errors.Is(err, modelfiles.ErrDamaged) {
		t.Fatalf("Prove again: %v", err)
	}
}

// INF-MS10, INF-MS5: Prove holds the section as a loan does. Closed by its
// owner while Prove holds it, the section is released once, after the
// proof; with no loan and no close, the end of a proof frees nothing.
func TestProveHoldsTheSection(t *testing.T) {
	f := newFixture(t, nil)
	recs, adm := records(t), admissions(t)
	got, err := Admit(context.Background(), adm, recs, f.pack, AdmitOptions{Object: f.digest})
	if err != nil {
		t.Fatal(err)
	}
	var rel releases
	s, err := FillAdmitted(context.Background(), adm, recs, got.Archive, f.digest, FillOptions{Release: rel.release})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Prove(ctx); !errors.Is(err, context.Canceled) || s.Freed() || rel.n.Load() != 0 {
		t.Fatalf("a cancelled proof: %v, freed %v, release %d", err, s.Freed(), rel.n.Load())
	}
	done := make(chan error)
	go func() { done <- s.Prove(context.Background()) }()
	s.Close()
	if err := <-done; err != nil && !errors.Is(err, modelfiles.ErrReleased) {
		t.Fatal(err)
	}
	if !s.Freed() || rel.n.Load() != 1 {
		t.Fatalf("after close and proof: freed %v, release %d", s.Freed(), rel.n.Load())
	}
}

// INF-MP13, INF-MP10: an admitted load decodes exp-fixed3-v1 units on a
// device beside the CPU with every escape applied, and the proof passes.
func TestFillAdmittedWithDevice(t *testing.T) {
	src, tensors := fusedObject()
	path := fixedArchive(t, src, tensors)
	recs, adm := records(t), admissions(t)
	digest := digestOf(src)
	got, err := Admit(context.Background(), adm, recs, path, AdmitOptions{Object: digest})
	if err != nil {
		t.Fatal(err)
	}
	dev := newFakeDevice(8, 2)
	var r FillReport
	s, err := FillAdmitted(context.Background(), adm, recs, got.Archive, digest, FillOptions{Workers: 4, Device: dev, Report: &r})
	if err != nil {
		t.Fatal(err)
	}
	if r.DeviceUnits == 0 || dev.busy.Load() {
		t.Fatalf("report %+v, busy %v", r, dev.busy.Load())
	}
	if err := s.Prove(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(sectionBytes(t, s), src) {
		t.Fatal("the section differs from the object")
	}
}

// INF-MP13: the admission folder is private, and an admission that does
// not parse or names another archive is no admission.
func TestAdmissionsRecords(t *testing.T) {
	adm := admissions(t)
	a := Admission{Archive: digestOf([]byte("a")), Object: digestOf([]byte("o")), Path: filepath.Join(t.TempDir(), "a.zip"),
		Identity: "1:2:3", Size: 10, IndexDigest: digestfmt.Hex(make([]byte, 32)), Entry: "m.safetensors", How: AdmittedDecoded}
	if err := adm.put(a); err != nil {
		t.Fatal(err)
	}
	if got, ok := adm.Lookup(a.Archive, a.Object); !ok || got != a {
		t.Fatalf("lookup %+v (%v)", got, ok)
	}
	p, _ := adm.path(a.Archive, a.Object)
	if err := os.WriteFile(p, []byte(`{"version":1,"archive":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := adm.Lookup(a.Archive, a.Object); ok {
		t.Fatal("a broken admission was answered")
	}
	if _, err := OpenAdmissions("relative"); err == nil {
		t.Fatal("a relative admission folder was opened")
	}
}
