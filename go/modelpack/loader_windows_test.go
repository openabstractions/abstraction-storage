package modelpack

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/openabstractions/abstraction-storage/go/modelfiles"
)

// storeBed is the runtime's model store under one root, as the runtime's
// packer writes it, and a loader a provider host opens over it.
type storeBed struct {
	root    string
	folders StoreFolders
	recs    *modelfiles.SpanRecords
	adm     *Admissions
	runtime *Catalogue
	models  string
	logs    *lockedLogs
}

type lockedLogs struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedLogs) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(&l.b, format+"\n", args...)
}

func (l *lockedLogs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func newStoreBed(t *testing.T, replace bool) *storeBed {
	t.Helper()
	root := filepath.Join(t.TempDir(), "models")
	b := &storeBed{root: root, folders: Folders(root), models: filepath.Join(t.TempDir(), "downloads"), logs: &lockedLogs{}}
	var err error
	if b.recs, err = modelfiles.OpenSpanRecords(b.folders.Spans); err != nil {
		t.Fatal(err)
	}
	if b.adm, err = OpenAdmissions(b.folders.Admissions); err != nil {
		t.Fatal(err)
	}
	policy := DefaultPackPolicy()
	policy.ReplacePlain = replace
	if b.runtime, err = OpenCatalogue(CatalogueOptions{Context: t.Context(), Dir: b.folders.Catalogue, Policy: &policy, PathReaders: noReaders, Logf: b.logs.logf}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(b.models, 0o700); err != nil {
		t.Fatal(err)
	}
	return b
}

// pack packs data as the runtime's packer does on a proven download.
func (b *storeBed) pack(t *testing.T, name string, data []byte) (IngestFile, IngestResult) {
	t.Helper()
	path := filepath.Join(b.models, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	f := IngestFile{Path: path, Digest: digestOf(data)}
	policy := DefaultPackPolicy()
	p, err := NewPacker(PackerOptions{Records: b.recs, Admissions: b.adm, Catalogue: b.runtime, Dir: b.folders.Packages,
		Lease: newPackLease(), Readings: &packConditions{}, Policy: &policy, Rates: fast, Logf: b.logs.logf})
	if err != nil {
		t.Fatal(err)
	}
	return f, p.PackOnIngest(context.Background(), f)
}

func (b *storeBed) loader(t *testing.T, cond Conditions) *Loader {
	t.Helper()
	l, err := OpenLoader(b.root, LoaderOptions{Context: t.Context(), Name: "test", Conditions: cond, Workers: 2, Logf: b.logs.logf})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// INF-MP17, rulings 2026-11-22 §2 (amended A4): a provider host's loader
// chooses the admitted package, fills its section with no hash on the way,
// and lends it unproven. The proof after the loan runs on its own, holds the
// section after the owner lets it go, and reports the proven fill to the
// catalogue, which marks it and removes nothing. The runtime's catalogue
// settles the entry: with replace_plain on and no path reader, the plain
// file leaves, and the loader then still fills from the package.
func TestLoaderFillsFromAPackageAndTheRuntimeSettles(t *testing.T) {
	b := newStoreBed(t, true)
	data := bf16Model()
	f, r := b.pack(t, "model.safetensors", data)
	if r.Outcome != IngestPacked {
		t.Fatalf("outcome %+v; log:\n%s", r, b.logs)
	}
	l := b.loader(t, mainsIdleConditions{})
	rep, ok := l.Package(f.Digest)
	if !ok || rep.Kind != KindArchive || rep.Digest != r.Admission.Archive {
		t.Fatalf("package %+v (%v); log:\n%s", rep, ok, b.logs)
	}
	var rel releases
	s, report, err := l.Fill(context.Background(), rep, f.Digest, int64(len(data)), rel.release)
	if err != nil {
		t.Fatal(err)
	}
	if s.Proven() || report.Decision.Chosen != DecodeCPU {
		t.Fatalf("the fill hashed its bytes or chose %+v", report.Decision)
	}
	// The proof takes its hold before the loan, as a provider calls it.
	l.Prove(s, rep, func(err error) { t.Errorf("damaged: %v", err) })
	got := sectionBytes(t, s)
	// The owner lets the section go at once, as a provider does after the
	// loan; the proof's hold keeps it.
	s.Close()
	l.Wait()
	if !bytes.Equal(got, data) || !s.Proven() || rel.n.Load() != 1 {
		t.Fatalf("proven %v, released %d; log:\n%s", s.Proven(), rel.n.Load(), b.logs)
	}
	e, _ := b.runtime.Lookup(f.Digest)
	i := slices.IndexFunc(e.Representations, func(x Representation) bool { return x.Kind == KindArchive })
	if i < 0 || !e.Representations[i].FillProven || !e.Has(KindPlain) {
		t.Fatalf("entry after the proof %+v", e)
	}
	plainKept(t, f, data)
	if removed, err := l.Catalogue().Settle(); err != nil || len(removed) != 0 {
		t.Fatalf("a provider's catalogue settled %v (%v)", removed, err)
	}
	removed, err := b.runtime.Settle()
	if err != nil || !slices.Equal(removed, []string{f.Path}) {
		t.Fatalf("runtime settle removed %v (%v); log:\n%s", removed, err, b.logs)
	}
	if _, err := os.Stat(f.Path); !os.IsNotExist(err) {
		t.Fatalf("the plain file stands: %v", err)
	}
	again, ok := l.Package(f.Digest)
	if !ok {
		t.Fatal("no package after the plain file left")
	}
	s2, _, err := l.Fill(context.Background(), again, f.Digest, int64(len(data)), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if !bytes.Equal(sectionBytes(t, s2), data) {
		t.Fatal("the package's fill differs from the object")
	}
}

// INF-MP16: with replace_plain off, a proven fill is marked and every plain
// file stays through the runtime's settle pass.
func TestSettleKeepsPlainFilesWhilePolicyIsOff(t *testing.T) {
	b := newStoreBed(t, false)
	data := bf16Model()
	f, r := b.pack(t, "model.safetensors", data)
	l := b.loader(t, mainsIdleConditions{})
	s, _, err := l.Fill(context.Background(), mustPackage(t, l, f.Digest), f.Digest, int64(len(data)), nil)
	if err != nil {
		t.Fatal(err)
	}
	l.Prove(s, Representation{Kind: KindArchive, Digest: r.Admission.Archive}, nil)
	s.Close()
	l.Wait()
	if removed, err := b.runtime.Settle(); err != nil || len(removed) != 0 {
		t.Fatalf("removed %v (%v)", removed, err)
	}
	plainKept(t, f, data)
}

func mustPackage(t *testing.T, l *Loader, object string) Representation {
	t.Helper()
	r, ok := l.Package(object)
	if !ok {
		t.Fatal("no package")
	}
	return r
}

// Amended A4: bytes the proof finds other than the object's mark the
// section damaged, call the borrowers' restart, and the loader passes the
// package over from then on, logging why; nothing is reported proven.
func TestLoaderProofFindsDamage(t *testing.T) {
	b := newStoreBed(t, true)
	data := bf16Model()
	f, r := b.pack(t, "model.safetensors", data)
	pkg := r.Package
	read, err := ReadZip(pkg)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(read.Files[0].Index.Chunks, func(c ChunkEntry) bool { return c.Encoding == EncodingStored })
	if i < 0 {
		t.Fatal("no stored unit")
	}
	raw, err := os.ReadFile(pkg)
	if err != nil {
		t.Fatal(err)
	}
	raw[read.Files[0].Extent.Offset+read.Files[0].Index.Chunks[i].PackedOffset] ^= 0xff
	writeInPlace(t, pkg, raw)
	l := b.loader(t, mainsIdleConditions{})
	rep := mustPackage(t, l, f.Digest)
	s, _, err := l.Fill(context.Background(), rep, f.Digest, int64(len(data)), nil)
	if err != nil {
		t.Fatalf("the load hashed the bytes: %v", err)
	}
	var damaged error
	l.Prove(s, rep, func(err error) { damaged = err })
	s.Close()
	l.Wait()
	if !errors.Is(damaged, modelfiles.ErrDigest) || !s.Damaged() {
		t.Fatalf("damage %v, section damaged %v", damaged, s.Damaged())
	}
	if _, ok := l.Package(f.Digest); ok {
		t.Fatalf("a damaged package is still chosen; log:\n%s", b.logs)
	}
	// The mark outlives the process: a loader opened afresh passes the
	// package over, and the runtime's catalogue holds it damaged.
	if _, ok := b.loader(t, mainsIdleConditions{}).Package(f.Digest); ok {
		t.Fatal("a fresh loader chose the damaged package")
	}
	e, _ := b.runtime.Lookup(f.Digest)
	if i := slices.IndexFunc(e.Representations, func(x Representation) bool { return x.Kind == KindArchive }); i < 0 ||
		!e.Representations[i].Damaged || e.Representations[i].FillProven {
		t.Fatalf("entry %+v", e)
	}
	if removed, _ := b.runtime.Settle(); len(removed) != 0 {
		t.Fatalf("a damaged package's plain file was removed: %v", removed)
	}
	plainKept(t, f, data)
}

// Rulings 2026-11-22 §2 (Decoding devices: chunk proofs are deferred on
// battery): on battery the proof waits for the next fill, the section is let
// go and nothing is reported.
func TestLoaderDefersTheProofOnBattery(t *testing.T) {
	b := newStoreBed(t, true)
	data := bf16Model()
	f, _ := b.pack(t, "model.safetensors", data)
	l := b.loader(t, onBattery{})
	rep := mustPackage(t, l, f.Digest)
	var rel releases
	s, _, err := l.Fill(context.Background(), rep, f.Digest, int64(len(data)), rel.release)
	if err != nil {
		t.Fatal(err)
	}
	l.Prove(s, rep, nil)
	s.Close()
	l.Wait()
	if s.Proven() || rel.n.Load() != 1 || !strings.Contains(b.logs.String(), "waits for mains power") {
		t.Fatalf("proven %v, released %d; log:\n%s", s.Proven(), rel.n.Load(), b.logs)
	}
	e, _ := b.runtime.Lookup(f.Digest)
	if slices.ContainsFunc(e.Representations, func(x Representation) bool { return x.FillProven }) {
		t.Fatal("a deferred proof was reported")
	}
}

// INF-MP17: a fill counted at another length than the admitted index holds
// is refused before a section exists, and release is called once.
func TestLoaderRefusesAnotherLength(t *testing.T) {
	b := newStoreBed(t, true)
	data := bf16Model()
	f, _ := b.pack(t, "model.safetensors", data)
	l := b.loader(t, mainsIdleConditions{})
	var rel releases
	if _, _, err := l.Fill(context.Background(), mustPackage(t, l, f.Digest), f.Digest, int64(len(data))-1, rel.release); !errors.Is(err, ErrNotAdmitted) || rel.n.Load() != 1 {
		t.Fatalf("another length: %v, released %d", err, rel.n.Load())
	}
}

// INF-MP17 (rulings 2026-11-22 §2, Loans: a STORED entry is a file region):
// an admitted entry of stored units alone is lent as a region of the
// package file, through a handle that keeps other writers out, with no
// fill. An encoded entry, and an object OA holds no span record of, are
// refused with the errors that send the loader to a fill.
func TestAdmittedRegionOfAStoredEntry(t *testing.T) {
	recs, adm := records(t), admissions(t)
	dir := t.TempDir()
	data := randomBytes(3<<20+12345, 91)
	digest := digestOf(data)
	var buf bytes.Buffer
	if _, err := WriteZip(&buf, []ArchiveSource{{Path: "model.bin", Data: data}}, fast, nil); err != nil {
		t.Fatal(err)
	}
	pack := filepath.Join(dir, "stored.oa.zip")
	if err := os.WriteFile(pack, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	archive := fileDigest(t, pack)
	// A vouched admission writes no span record: no region yet.
	if _, err := Admit(context.Background(), adm, recs, pack, AdmitOptions{Object: digest, Archive: archive}); err != nil {
		t.Fatal(err)
	}
	if _, err := AdmittedRegion(adm, recs, archive, digest); !errors.Is(err, ErrUnrecorded) {
		t.Fatalf("a vouched entry with no record: %v", err)
	}
	if _, err := Admit(context.Background(), adm, recs, pack, AdmitOptions{Object: digest}); err != nil {
		t.Fatal(err)
	}
	region, err := AdmittedRegion(adm, recs, archive, digest)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, region.Length)
	if _, err := region.File.ReadAt(got, region.Offset); err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("the region differs from the object")
	}
	if f, err := os.OpenFile(pack, os.O_WRONLY, 0); err == nil {
		f.Close()
		t.Fatal("the package was writable while its region was lent")
	}
	if err := region.Close(); err != nil {
		t.Fatal(err)
	}
	// An encoded entry is filled instead.
	fx := newFixture(t, nil)
	if _, err := Admit(context.Background(), adm, recs, fx.pack, AdmitOptions{Object: fx.digest}); err != nil {
		t.Fatal(err)
	}
	if _, err := AdmittedRegion(adm, recs, fileDigest(t, fx.pack), fx.digest); !errors.Is(err, ErrEncoded) {
		t.Fatalf("an encoded entry: %v", err)
	}
}

// INF-MP16, INF-MP17: a loader whose engine reads by path records the file
// as read by path, once, and logs that it passes OA's package over; the
// entry then keeps every plain file through the runtime's settle pass.
func TestReadsByPathKeepsThePlainFile(t *testing.T) {
	b := newStoreBed(t, true)
	data := bf16Model()
	f, _ := b.pack(t, "model.safetensors", data)
	l := b.loader(t, mainsIdleConditions{})
	l.ReadsByPath(f.Digest, f.Path, int64(len(data)), "llama-server")
	l.ReadsByPath(f.Digest, f.Path, int64(len(data)), "llama-server")
	e, _ := b.runtime.Lookup(f.Digest)
	if !e.PathReaders || strings.Count(b.logs.String(), "llama-server reads it by path") != 2 {
		t.Fatalf("entry %+v; log:\n%s", e, b.logs)
	}
	s, _, err := l.Fill(context.Background(), mustPackage(t, l, f.Digest), f.Digest, int64(len(data)), nil)
	if err != nil {
		t.Fatal(err)
	}
	l.Prove(s, mustPackage(t, l, f.Digest), nil)
	s.Close()
	l.Wait()
	if removed, _ := b.runtime.Settle(); len(removed) != 0 {
		t.Fatalf("a path-read plain file was removed: %v", removed)
	}
	plainKept(t, f, data)
}

// INF-MP16: writers in two processes share the catalogue folder (the
// runtime's packer and a provider host's proven fill). Each read, change
// and write holds the folder's lock, so no writer puts back an entry
// another changed meanwhile: every representation and the sticky path
// reader survive concurrent records.
func TestCatalogueWritersInTwoProcessesLoseNothing(t *testing.T) {
	b := newStoreBed(t, true)
	data := randomBytes(4096, 93)
	object := digestOf(data)
	// Fewer than maxRepresentations, so none is dropped by the bound.
	const n = 14
	paths := make([]string, n)
	for i := range paths {
		paths[i] = filepath.Join(b.models, fmt.Sprintf("copy-%02d.bin", i))
		if err := os.WriteFile(paths[i], data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	other, err := OpenCatalogue(CatalogueOptions{Context: t.Context(), Dir: b.folders.Catalogue, KeepPlain: true, Logf: b.logs.logf})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i, p := range paths {
		c := b.runtime
		if i%2 == 1 {
			c = other
		}
		wg.Go(func() {
			if i == n/2 {
				if err := c.RecordPathRead(p, object, int64(len(data))); err != nil {
					t.Error(err)
				}
				return
			}
			id, err := identityOf(p)
			if err != nil {
				t.Error(err)
				return
			}
			if err := c.record(object, int64(len(data)), false, Representation{Kind: KindPlain, Digest: object, Size: int64(len(data)), Path: p, Identity: id}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	e, ok := b.runtime.Lookup(object)
	if !ok || !e.PathReaders || len(e.Representations) != n {
		t.Fatalf("path readers %v, %d representations, want %d", e.PathReaders, len(e.Representations), n)
	}
}

// onBattery reads battery power.
type onBattery struct{ mainsIdleConditions }

func (onBattery) OnBattery() (bool, error) { return true, nil }

// mainsIdleConditions read mains power and idle cores.
type mainsIdleConditions struct{}

func (mainsIdleConditions) OnBattery() (bool, error) { return false, nil }
func (mainsIdleConditions) CoresBusy(context.Context, time.Duration, time.Duration) (float64, error) {
	return 0, nil
}

// INF-MP17: one proof runs at a time and none waits holding its section. A
// section whose fill finds a proof running is let go at once, and its
// package is proved from disk once the running proof ends: a whole package
// is reported proven, a damaged one is marked damaged and its borrowers'
// restart is called.
func TestLoaderProvesOverlappingFillsFromDisk(t *testing.T) {
	for _, damage := range []bool{false, true} {
		t.Run(fmt.Sprintf("damaged %v", damage), func(t *testing.T) {
			b := newStoreBed(t, true)
			data := bf16Model()
			f, r := b.pack(t, "model.safetensors", data)
			if damage {
				read, err := ReadZip(r.Package)
				if err != nil {
					t.Fatal(err)
				}
				i := slices.IndexFunc(read.Files[0].Index.Chunks, func(c ChunkEntry) bool { return c.Encoding == EncodingStored })
				raw, err := os.ReadFile(r.Package)
				if err != nil || i < 0 {
					t.Fatalf("no stored unit (%v)", err)
				}
				raw[read.Files[0].Extent.Offset+read.Files[0].Index.Chunks[i].PackedOffset] ^= 0xff
				writeInPlace(t, r.Package, raw)
			}
			l := b.loader(t, mainsIdleConditions{})
			// A proof runs: the test holds the slot.
			l.proving <- struct{}{}
			rep := mustPackage(t, l, f.Digest)
			var rel releases
			s, _, err := l.Fill(context.Background(), rep, f.Digest, int64(len(data)), rel.release)
			if err != nil {
				t.Fatal(err)
			}
			var damaged error
			l.Prove(s, rep, func(err error) { damaged = err })
			s.Close()
			l.Wait()
			if s.Proven() || rel.n.Load() != 1 || !strings.Contains(b.logs.String(), "proved from disk after it") {
				t.Fatalf("proven %v, released %d; log:\n%s", s.Proven(), rel.n.Load(), b.logs)
			}
			// The running proof ends and proves what waits.
			l.provePending()
			select {
			case l.proving <- struct{}{}:
				<-l.proving
			default:
				t.Fatal("the proving slot was not given back")
			}
			e, _ := b.runtime.Lookup(f.Digest)
			i := slices.IndexFunc(e.Representations, func(x Representation) bool { return x.Kind == KindArchive })
			if i < 0 {
				t.Fatalf("entry %+v", e)
			}
			got := e.Representations[i]
			if damage != got.Damaged || damage == got.FillProven || damage != (damaged != nil) {
				t.Fatalf("damage %v: representation %+v, borrowers told %v; log:\n%s", damage, got, damaged, b.logs)
			}
		})
	}
}

// INF-MP16 (path readers are sticky): an entry that stands and does not read
// is rebuilt as read by path, and a record of another length than the entry
// is refused, so no writer clears the path reader.
func TestCatalogueRebuildKeepsPathReaders(t *testing.T) {
	b := newStoreBed(t, true)
	data := randomBytes(4096, 95)
	object := digestOf(data)
	p := filepath.Join(b.models, "model.bin")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.runtime.RecordPathRead(p, object, int64(len(data))); err != nil {
		t.Fatal(err)
	}
	entry, _ := b.runtime.path(object)
	if err := os.WriteFile(entry, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := identityOf(p)
	if err != nil {
		t.Fatal(err)
	}
	plain := Representation{Kind: KindPlain, Digest: object, Size: int64(len(data)), Path: p, Identity: id}
	if err := b.runtime.record(object, int64(len(data)), false, plain); err != nil {
		t.Fatal(err)
	}
	if e, ok := b.runtime.Lookup(object); !ok || !e.PathReaders {
		t.Fatalf("the rebuilt entry %+v (%v) lost its path reader", e, ok)
	}
	if err := b.runtime.record(object, int64(len(data))+1, false, plain); err == nil {
		t.Fatal("a record of another length replaced the entry")
	}
}

// INF-MP17: a proof whose read the operating system failed proves nothing:
// the package is neither marked damaged nor reported proven, and no
// borrower restarts.
func TestLoaderReadFailureIsNoDamage(t *testing.T) {
	b := newStoreBed(t, true)
	data := bf16Model()
	f, r := b.pack(t, "model.safetensors", data)
	l := b.loader(t, mainsIdleConditions{})
	var told error
	var outcome ProofOutcome
	failed := fmt.Errorf("%w: unit at 0: %w", ErrCorrupt, &os.PathError{Op: "read", Path: r.Package, Err: syscall.Errno(21)})
	l.settleProof(Representation{Kind: KindArchive, Digest: r.Admission.Archive}, f.Digest, failed, diskProof(f.Digest), func(o ProofOutcome, err error) {
		outcome = o
		if o == ProofDamaged {
			told = err
		}
	})
	if outcome != ProofReadFailed {
		t.Fatalf("the lender was told outcome %d, want ProofReadFailed", outcome)
	}
	e, _ := b.runtime.Lookup(f.Digest)
	i := slices.IndexFunc(e.Representations, func(x Representation) bool { return x.Kind == KindArchive })
	if i < 0 || e.Representations[i].Damaged || e.Representations[i].FillProven || told != nil {
		t.Fatalf("entry %+v, borrowers told %v", e, told)
	}
	if _, ok := l.Package(f.Digest); !ok {
		t.Fatal("a read failure passed the package over")
	}
}
