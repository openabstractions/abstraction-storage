package modelpack

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openabstractions/abstraction-storage/go/modelfiles"
)

// packConditions are injected readings: the power source and the disk's
// busy share, or errors for both.
type packConditions struct {
	battery atomic.Bool
	busy    float64
	err     error
	disks   atomic.Int32
}

func (c *packConditions) OnBattery() (bool, error) { return c.battery.Load(), c.err }

func (c *packConditions) DiskBusy(_ context.Context, path string, _ time.Duration) (float64, error) {
	c.disks.Add(1)
	return c.busy, c.err
}

// packLease is an injected lease: held, or granted with a channel the test
// closes to end it.
type packLease struct {
	held     bool
	lost     chan struct{}
	taken    atomic.Int32
	released atomic.Int32
	amount   atomic.Int64
	label    atomic.Value
}

func newPackLease() *packLease { return &packLease{lost: make(chan struct{})} }

func (l *packLease) TakeFree(_ context.Context, amount int64, label string) (<-chan struct{}, func(), error) {
	if l.held {
		return nil, nil, ErrResourceHeld
	}
	l.taken.Add(1)
	l.amount.Store(amount)
	l.label.Store(label)
	return l.lost, func() { l.released.Add(1) }, nil
}

// ingestBed is one provider host's state for packing: span records,
// admissions, the package folder and a model folder holding proven files.
type ingestBed struct {
	recs   *modelfiles.SpanRecords
	adm    *Admissions
	dir    string
	models string
	cond   *packConditions
	lease  *packLease
	logs   *strings.Builder
	logMu  sync.Mutex
}

func newIngestBed(t *testing.T) *ingestBed {
	t.Helper()
	root := t.TempDir()
	b := &ingestBed{recs: records(t), adm: admissions(t), dir: filepath.Join(root, "packages"), models: filepath.Join(root, "models"),
		cond: &packConditions{}, lease: newPackLease(), logs: &strings.Builder{}}
	if err := os.Mkdir(b.models, 0o700); err != nil {
		t.Fatal(err)
	}
	return b
}

func (b *ingestBed) packer(t *testing.T, edit func(*PackerOptions)) *Packer {
	t.Helper()
	policy := DefaultPackPolicy()
	policy.WatchEveryMS, policy.RetryAfterMS = 10, 20
	o := PackerOptions{Records: b.recs, Admissions: b.adm, Dir: b.dir, Lease: b.lease, Readings: b.cond, Policy: &policy, Rates: fast,
		Logf: func(format string, args ...any) {
			b.logMu.Lock()
			defer b.logMu.Unlock()
			fmt.Fprintf(b.logs, format+"\n", args...)
		}}
	if edit != nil {
		edit(&o)
	}
	p, err := NewPacker(o)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (b *ingestBed) log() string {
	b.logMu.Lock()
	defer b.logMu.Unlock()
	return b.logs.String()
}

// proven writes a downloaded model file whose download proved its digest.
func (b *ingestBed) proven(t *testing.T, name string, data []byte) IngestFile {
	t.Helper()
	path := filepath.Join(b.models, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return IngestFile{Path: path, Digest: digestOf(data)}
}

// leftovers is every file in the package and admission folders.
func (b *ingestBed) leftovers(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, dir := range []string{b.dir, b.adm.dir} {
		names, err := os.ReadDir(dir)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		for _, n := range names {
			out = append(out, filepath.Join(dir, n.Name()))
		}
	}
	return out
}

// plainKept fails the test unless the proven file stands unchanged.
func plainKept(t *testing.T, f IngestFile, data []byte) {
	t.Helper()
	got, err := os.ReadFile(f.Path)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the plain file did not stay: %v", err)
	}
}

// bf16Model is a safetensors file whose BF16 weights encode: sixteen
// 512 KiB units of a trained layer's values, more than the pack's 4 MiB
// write buffer holds encoded, and an F32 norm.
func bf16Model() []byte {
	return safetensorsFile(stTensor{"layer.weight", "BF16", weights(4<<20, 71, bf16)}, stTensor{"norm", "F32", randomBytes(4096, 72)})
}

// INF-MP15, rulings 2026-11-22 §2: a proven BF16 file whose units gain 3
// percent packs on mains power with the disk idle, under a lease taken from
// free memory and released at the end. The package is named by its bytes
// digest, admitted as packed with OA's span record of the object, and loads
// through FillAdmitted with no hash; its proof finds the proven bytes. The
// plain file stays.
func TestPackOnIngestPacksAndAdmits(t *testing.T) {
	b := newIngestBed(t)
	data := bf16Model()
	f := b.proven(t, "model.safetensors", data)
	p := b.packer(t, nil)
	r := p.PackOnIngest(context.Background(), f)
	if r.Outcome != IngestPacked || r.Err != nil || r.EncodedUnits == 0 {
		t.Fatalf("outcome %+v; log:\n%s", r, b.log())
	}
	archive := fileDigest(t, r.Package)
	if filepath.Dir(r.Package) != b.dir || filepath.Base(r.Package) != strings.TrimPrefix(archive, "sha256:")+".oa.zip" {
		t.Fatalf("package %s is not named by its bytes digest %s", r.Package, archive)
	}
	if r.Admission.How != AdmittedPacked || r.Admission.Archive != archive || r.Admission.Object != f.Digest || r.Admission.Path != r.Package {
		t.Fatalf("admission %+v", r.Admission)
	}
	if a, ok := b.adm.Lookup(archive, f.Digest); !ok || a != r.Admission {
		t.Fatalf("admission lookup %+v (%v)", a, ok)
	}
	rec, ok := b.recs.Lookup(f.Digest)
	if !ok || !slices.Equal(rec.Spans, spanSums(data)) {
		t.Fatal("the pack recorded no span record of the object")
	}
	if b.lease.taken.Load() != 1 || b.lease.released.Load() != 1 || b.lease.amount.Load() <= 0 ||
		b.lease.label.Load() != "packing model.safetensors" {
		t.Fatalf("lease taken %d, released %d, amount %d, label %v", b.lease.taken.Load(), b.lease.released.Load(), b.lease.amount.Load(), b.lease.label.Load())
	}
	if b.cond.disks.Load() != 2 {
		t.Fatalf("%d disk readings, want the file's volume and the package folder's", b.cond.disks.Load())
	}
	plainKept(t, f, data)
	s, err := FillAdmitted(context.Background(), b.adm, b.recs, archive, f.Digest, FillOptions{Workers: 2})
	if err != nil {
		t.Fatal(err)
	}
	if s.Proven() {
		t.Fatal("the admitted fill hashed on the path to the loan")
	}
	if err := s.Prove(context.Background()); err != nil || !s.Proven() {
		t.Fatalf("Prove: %v", err)
	}
	if !bytes.Equal(sectionBytes(t, s), data) {
		t.Fatal("the package's fill differs from the proven file")
	}
	// The same file packed again gives the same bytes and admits the
	// package in place.
	again := p.PackOnIngest(context.Background(), f)
	if again.Outcome != IngestPacked || again.Package != r.Package || len(b.leftovers(t)) != 2 {
		t.Fatalf("second pack %+v, leftovers %v", again, b.leftovers(t))
	}
}

// INF-MP15, INF-MP2: a file with no unit that gains 3 percent stays plain
// with OA's span record beside it, and no package or admission is left: a
// quantised GGUF (its Q8_0 tensor is stored and its F32 norm is never
// encoded), a BF16 tensor of noise, a file that is no weight file, and a
// BF16 model a path-reading app such as ComfyUI also uses.
func TestPackOnIngestKeepsPlain(t *testing.T) {
	quant := ggufFile(ggufTensor{"blk.0.attn_q.weight", 8, []uint64{32, 64}, randomBytes(64*34, 80)},
		ggufTensor{"output_norm.weight", 0, []uint64{256}, randomBytes(1024, 81)})
	noise := safetensorsFile(stTensor{"layer.weight", "BF16", randomBytes(1<<20, 82)})
	for _, c := range []struct {
		name, file string
		data       []byte
		readers    bool
		reason     string
	}{
		{"quantised GGUF", "model-q8.gguf", quant, false, "no tensor this machine encodes"},
		{"noise", "noise.safetensors", noise, false, "no unit gains 3 percent"},
		{"not weights", "tokenizer.json", []byte(`{"model":{"type":"BPE"}}`), false, "not a safetensors or GGUF file"},
		{"path readers", "comfy.safetensors", bf16Model(), true, "a path-reading app uses the model"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newIngestBed(t)
			f := b.proven(t, c.file, c.data)
			f.PathReaders = c.readers
			r := b.packer(t, nil).PackOnIngest(context.Background(), f)
			if r.Outcome != IngestPlain || r.Err != nil || !strings.Contains(r.Why, c.reason) {
				t.Fatalf("outcome %+v; log:\n%s", r, b.log())
			}
			rec, ok := b.recs.Lookup(f.Digest)
			if !ok || rec.Length != int64(len(c.data)) || !slices.Equal(rec.Spans, spanSums(c.data)) {
				t.Fatal("no span record beside the plain file")
			}
			// The record names the file as the ingest held it, so its
			// first load is lent as a recorded one.
			if binding, err := pathBinding(f.Path); err != nil || !rec.Holds(binding) {
				t.Fatalf("the record names %v, not the plain file's %q (%v)", rec.Bindings, binding, err)
			}
			if left := b.leftovers(t); len(left) != 0 {
				t.Fatalf("left %v", left)
			}
			plainKept(t, f, c.data)
		})
	}
}

// INF-MP15: the pack waits on battery, with the disk busy, while the lease
// reads held and while another program holds the file open for writing. A
// deferred pack writes nothing and takes no lease it does not release.
// Readings that fail count as mains power and an idle disk, are logged, and
// the pack runs.
func TestPackOnIngestDefers(t *testing.T) {
	for _, c := range []struct {
		name   string
		setup  func(*ingestBed)
		reason string
	}{
		{"battery", func(b *ingestBed) { b.cond.battery.Store(true) }, "on battery"},
		{"busy disk", func(b *ingestBed) { b.cond.busy = 0.9 }, "busy"},
		{"lease held", func(b *ingestBed) { b.lease.held = true }, "lease was not granted"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newIngestBed(t)
			c.setup(b)
			data := bf16Model()
			f := b.proven(t, "model.safetensors", data)
			r := b.packer(t, nil).PackOnIngest(context.Background(), f)
			if r.Outcome != IngestDeferred || !strings.Contains(r.Why, c.reason) {
				t.Fatalf("outcome %+v", r)
			}
			if left := b.leftovers(t); len(left) != 0 {
				t.Fatalf("left %v", left)
			}
			if b.lease.taken.Load() != b.lease.released.Load() {
				t.Fatalf("lease taken %d, released %d", b.lease.taken.Load(), b.lease.released.Load())
			}
			if _, ok := b.recs.Lookup(f.Digest); ok {
				t.Fatal("a deferred pack read the file")
			}
			plainKept(t, f, data)
		})
	}
	t.Run("file open for writing", func(t *testing.T) {
		b := newIngestBed(t)
		data := bf16Model()
		f := b.proven(t, "model.safetensors", data)
		w, err := os.OpenFile(f.Path, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		r := b.packer(t, nil).PackOnIngest(context.Background(), f)
		if r.Outcome != IngestDeferred || !strings.Contains(r.Why, "holds the file open") || b.lease.released.Load() != 1 {
			t.Fatalf("outcome %+v", r)
		}
	})
	t.Run("readings fail", func(t *testing.T) {
		b := newIngestBed(t)
		b.cond.err = errors.ErrUnsupported
		f := b.proven(t, "model.safetensors", bf16Model())
		r := b.packer(t, nil).PackOnIngest(context.Background(), f)
		if r.Outcome != IngestPacked || !strings.Contains(b.log(), "counted as mains") || !strings.Contains(b.log(), "counted as idle") {
			t.Fatalf("outcome %+v; log:\n%s", r, b.log())
		}
	})
}

// INF-MP15: a pack stopped while it encodes its first pass or writes its
// second leaves no package and no admission, and the plain file stays in
// use: a lease that ends or a machine that goes on battery defers it, and a
// caller that stops it fails it. A stop in the first pass ends it before a
// byte of the package is written. The partial package a killed pack left is
// removed when the next packer opens the folder, and one it cannot remove is
// logged and left.
func TestPackOnIngestInterrupted(t *testing.T) {
	for _, c := range []struct {
		name      string
		stop      func(b *ingestBed, cancel context.CancelFunc)
		outcome   string
		firstPass bool
	}{
		{"lease ends", func(b *ingestBed, _ context.CancelFunc) { close(b.lease.lost) }, IngestDeferred, false},
		{"on battery", func(b *ingestBed, _ context.CancelFunc) { b.cond.battery.Store(true) }, IngestDeferred, false},
		{"caller stops", func(_ *ingestBed, cancel context.CancelFunc) { cancel() }, IngestFailed, false},
		{"on battery in the first pass", func(b *ingestBed, _ context.CancelFunc) { b.cond.battery.Store(true) }, IngestDeferred, true},
		{"lease ends in the first pass", func(b *ingestBed, _ context.CancelFunc) { close(b.lease.lost) }, IngestDeferred, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newIngestBed(t)
			data := bf16Model()
			f := b.proven(t, "model.safetensors", data)
			p := b.packer(t, nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var once sync.Once
			stopHere := func(packCtx context.Context) {
				once.Do(func() {
					c.stop(b, cancel)
					<-packCtx.Done()
				})
			}
			var writes atomic.Int32
			afterPackWrite = func(packCtx context.Context) {
				writes.Add(1)
				if !c.firstPass {
					stopHere(packCtx)
				}
			}
			if c.firstPass {
				afterPackBatch = stopHere
			}
			defer func() { afterPackWrite, afterPackBatch = nil, nil }()
			r := p.PackOnIngest(ctx, f)
			if r.Outcome != c.outcome || r.Package != "" || r.Why != "the pack was stopped" {
				t.Fatalf("outcome %+v; log:\n%s", r, b.log())
			}
			if c.firstPass && writes.Load() != 0 {
				t.Fatalf("%d writes reached the package after a stop in the first pass", writes.Load())
			}
			if left := b.leftovers(t); len(left) != 0 {
				t.Fatalf("left %v", left)
			}
			if b.lease.taken.Load() != 1 || b.lease.released.Load() != 1 {
				t.Fatalf("lease taken %d, released %d", b.lease.taken.Load(), b.lease.released.Load())
			}
			plainKept(t, f, data)
		})
	}
	t.Run("killed", func(t *testing.T) {
		b := newIngestBed(t)
		b.packer(t, nil)
		partial := filepath.Join(b.dir, packTemp+"killed")
		if err := os.WriteFile(partial, []byte("PK\x03\x04"), 0o600); err != nil {
			t.Fatal(err)
		}
		b.packer(t, nil)
		if _, err := os.Stat(partial); !os.IsNotExist(err) {
			t.Fatalf("the partial package stayed: %v", err)
		}
		held, err := os.Create(filepath.Join(b.dir, packTemp+"held"))
		if err != nil {
			t.Fatal(err)
		}
		defer held.Close()
		b.packer(t, nil)
		if !strings.Contains(b.log(), "could not be removed") {
			t.Fatalf("a partial package held open stopped the packer or went unlogged:\n%s", b.log())
		}
	})
}

// INF-MP15, CLAUDE.md (OA repairs its own folders): a package standing under
// its bytes digest's name that no longer hashes to it is OA's own damaged
// package; the next pack of the same file replaces and admits it.
func TestPackOnIngestReplacesADamagedPackage(t *testing.T) {
	b := newIngestBed(t)
	data := bf16Model()
	f := b.proven(t, "model.safetensors", data)
	p := b.packer(t, nil)
	first := p.PackOnIngest(context.Background(), f)
	if first.Outcome != IngestPacked {
		t.Fatalf("first %+v", first)
	}
	good, err := os.ReadFile(first.Package)
	if err != nil {
		t.Fatal(err)
	}
	damaged := slices.Clone(good)
	damaged[len(damaged)/2] ^= 0x10
	if err := os.WriteFile(first.Package, damaged, 0o600); err != nil {
		t.Fatal(err)
	}
	again := p.PackOnIngest(context.Background(), f)
	if again.Outcome != IngestPacked || again.Package != first.Package || !strings.Contains(b.log(), "replacing the damaged package") {
		t.Fatalf("again %+v; log:\n%s", again, b.log())
	}
	if got, err := os.ReadFile(first.Package); err != nil || !bytes.Equal(got, good) {
		t.Fatalf("the damaged package was not replaced: %v", err)
	}
	if a, ok := b.adm.Lookup(again.Admission.Archive, f.Digest); !ok || a.Identity != again.Admission.Identity {
		t.Fatalf("admission %+v (%v)", a, ok)
	}
}

// INF-MP15: a memory fault reading the mapped file, as when its volume goes
// away or a sector cannot be read, fails the pack with the process still
// running, whichever goroutine touched the bytes: the header read on the
// caller's goroutine, a pack's encoders and hashes, and the plain file's
// hash.
func TestPackOnIngestSurvivesAFault(t *testing.T) {
	b := newIngestBed(t)
	data := bf16Model()
	f := b.proven(t, "model.safetensors", data)
	_, tensors, err := ReadTensors(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	gone, _, unmap, err := mapPinned(f.Path)
	if err != nil {
		t.Fatal(err)
	}
	unmap()
	p := b.packer(t, nil)
	expect := &modelfiles.SpanRecord{Digest: f.Digest, Length: int64(len(data))}
	r := p.mapped(context.Background(), f, gone, "", expect)
	if r.Outcome != IngestFailed || !errors.Is(r.Err, errSourceFault) {
		t.Fatalf("header read: %+v", r)
	}
	// The caller's goroutine is guarded here as mapped guards it.
	var packErr error
	func() {
		defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
		defer catchFault(func(err error) { packErr = err })
		_, packErr = packObject(context.Background(), io.Discard, gone, tensors, fast, nil, expect)
	}()
	if !errors.Is(packErr, errSourceFault) {
		t.Fatalf("pack: %v", packErr)
	}
	if _, _, err := hashOnce(context.Background(), gone); !errors.Is(err, errSourceFault) {
		t.Fatalf("plain hash: %v", err)
	}
	if left := b.leftovers(t); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

// INF-MP15: the pack checks every span it hashes and the whole digest
// against the proven object and refuses other bytes before any package
// byte is written: a file changed since its download was proven, with and
// without OA's span record of it. Nothing is admitted and no record of the
// changed bytes is made.
func TestPackOnIngestRefusesADigestMismatch(t *testing.T) {
	for _, recorded := range []bool{false, true} {
		t.Run(fmt.Sprintf("recorded %v", recorded), func(t *testing.T) {
			b := newIngestBed(t)
			data := bf16Model()
			f := b.proven(t, "model.safetensors", data)
			if recorded {
				if err := b.recs.Put(t.Context(), modelfiles.SpanRecord{Digest: f.Digest, Length: int64(len(data)), Spans: spanSums(data)}); err != nil {
					t.Fatal(err)
				}
			}
			changed := slices.Clone(data)
			changed[len(changed)-5000] ^= 0x40
			writeInPlace(t, f.Path, changed)
			var writes atomic.Int32
			afterPackWrite = func(context.Context) { writes.Add(1) }
			defer func() { afterPackWrite = nil }()
			r := b.packer(t, nil).PackOnIngest(context.Background(), f)
			if r.Outcome != IngestFailed || !errors.Is(r.Err, modelfiles.ErrDigest) {
				t.Fatalf("outcome %+v", r)
			}
			if writes.Load() != 0 {
				t.Fatalf("%d writes reached the package before the refusal", writes.Load())
			}
			if left := b.leftovers(t); len(left) != 0 {
				t.Fatalf("left %v", left)
			}
			if rec, ok := b.recs.Lookup(f.Digest); ok != recorded || ok && !slices.Equal(rec.Spans, spanSums(data)) {
				t.Fatalf("span record %v (%v) after the refusal", rec.Spans, ok)
			}
			if !strings.Contains(b.log(), "failed "+f.Path) {
				t.Fatalf("the refusal was not logged:\n%s", b.log())
			}
		})
	}
}

// INF-MP15: Run packs proven files in the background; a deferred file is
// tried again after the policy's retry time and packs once the machine is
// back on mains power.
func TestPackerRunRetriesDeferred(t *testing.T) {
	b := newIngestBed(t)
	b.cond.battery.Store(true)
	results := make(chan IngestResult, 4)
	p := b.packer(t, func(o *PackerOptions) {
		o.OnResult = func(_ IngestFile, r IngestResult) { results <- r }
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	f := b.proven(t, "model.safetensors", bf16Model())
	p.Proven(f)
	if r := <-results; r.Outcome != IngestDeferred {
		t.Fatalf("first %+v", r)
	}
	b.cond.battery.Store(false)
	select {
	case r := <-results:
		if r.Outcome != IngestPacked {
			t.Fatalf("retry %+v", r)
		}
	case <-t.Context().Done():
		t.Fatal("the deferred file was not tried again")
	}
}

// INF-MP15: a rate measurement that keeps failing defers the file up to
// the policy's measure_tries, and then the file stays plain with OA's span
// record, which gives it the no-hash load path, and the reason is logged.
func TestPackOnIngestGivesUpOnRates(t *testing.T) {
	b := newIngestBed(t)
	defer func(m func(context.Context, string, time.Duration) (Rates, error)) { measureRates = m }(measureRates)
	measureRates = func(context.Context, string, time.Duration) (Rates, error) {
		return Rates{}, errors.New("no disk rate")
	}
	data := bf16Model()
	f := b.proven(t, "model.safetensors", data)
	p := b.packer(t, func(o *PackerOptions) {
		o.Rates = Rates{}
		o.Policy.MeasureTries = 3
	})
	for i := range 2 {
		if r := p.PackOnIngest(context.Background(), f); r.Outcome != IngestDeferred || !strings.Contains(r.Why, "could not be measured") {
			t.Fatalf("try %d: %+v", i+1, r)
		}
		if _, ok := b.recs.Lookup(f.Digest); ok {
			t.Fatalf("try %d wrote a span record", i+1)
		}
	}
	r := p.PackOnIngest(context.Background(), f)
	if r.Outcome != IngestPlain || !strings.Contains(r.Why, "could not be measured in 3 tries") {
		t.Fatalf("third try %+v", r)
	}
	if rec, ok := b.recs.Lookup(f.Digest); !ok || !slices.Equal(rec.Spans, spanSums(data)) {
		t.Fatal("no span record after giving up")
	}
	if !strings.Contains(b.log(), "plain "+f.Path) || !strings.Contains(b.log(), "could not be measured in 3 tries") {
		t.Fatalf("the reason was not logged:\n%s", b.log())
	}
	if left := b.leftovers(t); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
	plainKept(t, f, data)
}

// INF-MP15: the pack policy is data; values out of bounds and unknown
// fields are refused.
func TestPackPolicy(t *testing.T) {
	if p := DefaultPackPolicy(); p.check() != nil || p.LeaseResource == "" {
		t.Fatalf("default %+v", p)
	}
	for _, bad := range []string{
		`{"disk_busy_max":0,"disk_window_ms":1000,"watch_every_ms":5000,"retry_after_ms":60000,"lease_resource":"card:0"}`,
		`{"disk_busy_max":0.2,"disk_window_ms":1000,"watch_every_ms":60000,"retry_after_ms":60000,"lease_resource":"card:0"}`,
		`{"disk_busy_max":0.2,"disk_window_ms":1000,"watch_every_ms":5000,"retry_after_ms":60000,"lease_resource":""}`,
		`{"disk_busy_max":0.2,"disk_window_ms":1000,"watch_every_ms":5000,"retry_after_ms":60000,"measure_tries":5,"lease_resource":"memory","x":1}`,
		`{"disk_busy_max":0.2,"disk_window_ms":1000,"watch_every_ms":5000,"retry_after_ms":60000,"measure_tries":0,"lease_resource":"memory"}`,
	} {
		if _, err := ParsePackPolicy([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

// pathBinding is the binding of the file at path, read through a handle of
// its own.
func pathBinding(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	//unchecked: a read-only handle opened only for the binding
	defer f.Close()
	return modelfiles.FileBinding(f.Fd())
}
