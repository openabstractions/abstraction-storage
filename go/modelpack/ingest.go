package modelpack

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/openabstractions/abstraction-identity/go/privatedir"
	digestfmt "github.com/openabstractions/abstraction-storage/go/digest"

	"github.com/openabstractions/abstraction-identity/noreplace"
	"github.com/openabstractions/abstraction-resource/go/platform"
	"github.com/openabstractions/abstraction-storage/go/modelfiles"
)

// Pack on ingest:
// after a download is proven, OA packs the model file in the background,
// on mains power with the disk idle and under a resource lease that asks
// nobody to yield. A file packs only when at least one unit encodes with a
// gain of 3 percent or more; every other file stays plain with
// OA's span record beside it. The pack checks every span of the bytes it
// packs against the proven object as it writes, and the finished package
// is admitted (Admit, "packed"), which decodes it whole once. The plain
// file always stays: the package replaces it only once catalogue
// representations name the package, its fill is proven bit-exact, and no
// path-reading app uses the model.

//go:embed packpolicy.json
var packPolicyJSON []byte

// PackPolicy is when a background pack runs, as data.
type PackPolicy struct {
	// DiskBusyMax is the busy share, above zero and at most 1, of the
	// plain file's volume over DiskWindowMS above which the pack waits.
	DiskBusyMax  float64 `json:"disk_busy_max"`
	DiskWindowMS int     `json:"disk_window_ms"`
	// WatchEveryMS is how often a running pack reads the power source and
	// renews its lease; it stays well inside a lease's 30 s lifetime.
	WatchEveryMS int `json:"watch_every_ms"`
	// RetryAfterMS is how long a deferred file waits before Run tries it
	// again.
	RetryAfterMS int `json:"retry_after_ms"`
	// MeasureTries is how many times a file waits on a rate measurement
	// that fails before it stays plain.
	MeasureTries int `json:"measure_tries"`
	// LeaseResource is the resource the pack's working set is leased on.
	LeaseResource string `json:"lease_resource"`
	// ReplacePlain says every loader of OA's chooses a representation
	// (Catalogue.Choose), so a plain file OA downloaded may leave once a
	// package's fill is proven by a complete read back and no app reads it
	// by path.
	ReplacePlain bool `json:"replace_plain"`
	// MinEncodedShare is the share of a file's bytes, above zero and at
	// most 1, its header's tensors of a type this machine encodes must hold
	// before a package is written; a file below it stays plain.
	MinEncodedShare float64 `json:"min_encoded_share"`
}

// check refuses a policy outside its bounds.
func (p PackPolicy) check() error {
	if p.DiskBusyMax <= 0 || p.DiskBusyMax > 1 || p.DiskWindowMS < 10 || p.DiskWindowMS > 10_000 ||
		p.WatchEveryMS < 10 || p.WatchEveryMS > 10_000 || p.RetryAfterMS < 10 || p.RetryAfterMS > 86_400_000 ||
		p.MeasureTries < 1 || p.MeasureTries > 100 || p.LeaseResource == "" ||
		p.MinEncodedShare <= 0 || p.MinEncodedShare > 1 {
		return fmt.Errorf("modelpack: pack policy %+v is out of bounds", p)
	}
	return nil
}

// ParsePackPolicy reads a pack policy as packpolicy.json holds it and
// refuses one out of bounds or with an unknown field.
func ParsePackPolicy(b []byte) (PackPolicy, error) {
	var p PackPolicy
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return PackPolicy{}, fmt.Errorf("modelpack: pack policy: %w", err)
	}
	return p, p.check()
}

var defaultPackPolicy = sync.OnceValue(func() PackPolicy {
	p, err := ParsePackPolicy(packPolicyJSON)
	if err != nil {
		panic(err)
	}
	return p
})

// DefaultPackPolicy is the policy packpolicy.json holds.
func DefaultPackPolicy() PackPolicy { return defaultPackPolicy() }

// PackConditions are the machine's readings a background pack waits on. A
// test injects its own.
type PackConditions interface {
	// OnBattery reports whether the machine runs from its battery.
	OnBattery() (bool, error)
	// DiskBusy is the share of time, from 0 to 1, the disks of the volume
	// holding path were busy over window.
	DiskBusy(ctx context.Context, path string, window time.Duration) (float64, error)
}

type systemPackConditions struct{}

// SystemPackConditions reads the power source and the volume's disk
// counters through resource's platform binding. Elsewhere both readings
// fail, and the pack counts the machine as on mains with an idle disk and
// logs it.
func SystemPackConditions() PackConditions { return systemPackConditions{} }

func (systemPackConditions) OnBattery() (bool, error) {
	p, err := platform.ReadPower()
	return p.OnBattery, err
}

func (systemPackConditions) DiskBusy(ctx context.Context, path string, window time.Duration) (float64, error) {
	a, err := platform.ReadDiskTimes(path)
	if err != nil {
		return 0, err
	}
	t := time.NewTimer(window)
	select {
	case <-ctx.Done():
		t.Stop()
		return 0, ctx.Err()
	case <-t.C:
	}
	b, err := platform.ReadDiskTimes(path)
	if err != nil {
		return 0, err
	}
	share, ok := b.Busy(a)
	if !ok {
		return 0, errors.New("modelpack: the disk counters did not move forward")
	}
	return share, nil
}

// ErrResourceHeld: the resource the pack leases is held or being asked for,
// and a pack takes nothing from another holder; it waits.
var ErrResourceHeld = errors.New("modelpack: the resource is held; the pack waits")

// PackLease is the lease a background pack runs under.
type PackLease interface {
	// TakeFree holds amount bytes of the lease resource for the pack,
	// asking nobody to yield, labelled with label. It returns
	// ErrResourceHeld when the resource service reads held. lost closes when
	// the lease ends while the pack runs; release ends it and is called
	// once.
	TakeFree(ctx context.Context, amount int64, label string) (lost <-chan struct{}, release func(), err error)
}

// The outcomes of PackOnIngest.
const (
	// IngestPacked: the package was written and admitted; the plain file
	// stays.
	IngestPacked = "packed"
	// IngestPlain: the file stays plain with OA's span record beside it.
	IngestPlain = "plain"
	// IngestDeferred: the machine was not idle on mains power, the lease
	// was held, the file was busy or the rates could not be measured; Run
	// tries it again later. After policy.MeasureTries failed measurements
	// the file stays plain.
	IngestDeferred = "deferred"
	// IngestFailed: the pack failed or was refused; the plain file stays
	// in use.
	IngestFailed = "failed"
)

// IngestFile is a model file whose download is proven: its absolute Path
// and the Digest it was proven to have. PathReaders says an app that reads
// model files by path, such as a picture app, also uses it; such a file stays
// plain.
type IngestFile struct {
	Path        string
	Digest      string
	PathReaders bool
}

// IngestResult is what one PackOnIngest did: its Outcome, Why in words, for
// a packed file the Package path, its Admission and how many units were
// encoded, the Representations of the file the catalogue recorded, and the
// error behind a failed or deferred outcome.
type IngestResult struct {
	Outcome         string
	Why             string
	Package         string
	Admission       Admission
	EncodedUnits    int
	Representations []Representation
	Err             error

	// plainIdentity is the identity of the plain file the pack read, taken
	// while its handle refused other writers; encodings are the packed
	// archive's.
	plainIdentity string
	encodings     []string
}

// PackerOptions configure a Packer. Records and Admissions are the
// provider host's span records and admissions; Dir is the absolute folder,
// private to this account, the packages are written in; Lease is the
// resource lease packs run under. Readings defaults to
// SystemPackConditions, Policy to DefaultPackPolicy and Logf to log.Printf.
// Rates, when its Disk rate is set, are the machine's rates; otherwise the
// first pack measures them (MeasureRates). Catalogue, when not nil, records
// the representations of each file packed or kept plain.
// CheckSpace, when not nil, is asked before a package is written whether
// the package folder's volume keeps its floor after n more bytes; an error
// defers the pack. OnResult, when not nil, gets each of Run's results.
type PackerOptions struct {
	Records    *modelfiles.SpanRecords
	Admissions *Admissions
	Catalogue  *Catalogue
	Dir        string
	Lease      PackLease
	Readings   PackConditions
	Policy     *PackPolicy
	Rates      Rates
	CheckSpace func(dir string, n int64) error
	Logf       func(string, ...any)
	OnResult   func(IngestFile, IngestResult)
}

// Packer packs proven model files into admitted packages.
type Packer struct {
	o      PackerOptions
	policy PackPolicy

	ratesMu sync.Mutex
	rates   Rates
	// unmeasured counts, by digest, the packs a failed rate measurement
	// deferred.
	unmeasured map[string]int

	mu      sync.Mutex
	pending map[string]*pendingFile
	wake    chan struct{}
}

type pendingFile struct {
	file IngestFile
	due  time.Time
}

// packTemp starts the name of a package a pack is still writing.
const packTemp = ".pack-"

// NewPacker opens the package folder through privatedir, creating it when
// needed, and removes the partly written packages a killed pack left; one it
// cannot remove is logged and left. One Packer writes in a folder.
func NewPacker(o PackerOptions) (*Packer, error) {
	if o.Records == nil || o.Admissions == nil || o.Lease == nil {
		return nil, errors.New("modelpack: a packer needs OA's span records, admissions and a lease")
	}
	if !filepath.IsAbs(o.Dir) {
		return nil, errors.New("modelpack: the package folder must be an absolute path")
	}
	policy := DefaultPackPolicy()
	if o.Policy != nil {
		if err := o.Policy.check(); err != nil {
			return nil, err
		}
		policy = *o.Policy
	}
	if o.Readings == nil {
		o.Readings = SystemPackConditions()
	}
	if o.Logf == nil {
		o.Logf = log.Printf
	}
	if err := privatedir.Ensure(o.Dir); err != nil {
		return nil, fmt.Errorf("modelpack: the package folder: %w", err)
	}
	o.Dir = filepath.Clean(o.Dir)
	stale, err := filepath.Glob(filepath.Join(o.Dir, packTemp+"*"))
	if err != nil {
		return nil, err
	}
	for _, p := range stale {
		if err := os.Remove(p); err != nil {
			o.Logf("modelpack: a partly written package stays, it could not be removed: %v", err)
		}
	}
	return &Packer{o: o, policy: policy, rates: o.Rates, unmeasured: map[string]int{}, pending: map[string]*pendingFile{},
		wake: make(chan struct{}, 1)}, nil
}

// Proven queues f for Run once its download is proven. A file already
// queued under the same digest is replaced and tried at once.
func (p *Packer) Proven(f IngestFile) {
	p.mu.Lock()
	p.pending[f.Digest] = &pendingFile{file: f}
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// Run packs the queued files one at a time, in the background, until ctx
// ends. A deferred file is tried again after the policy's retry time; every
// other outcome leaves the queue.
func (p *Packer) Run(ctx context.Context) {
	for {
		f, wait, ok := p.next()
		if !ok {
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-p.wake:
				t.Stop()
			case <-t.C:
			}
			continue
		}
		r := p.PackOnIngest(ctx, f)
		if ctx.Err() != nil {
			return
		}
		p.mu.Lock()
		if cur := p.pending[f.Digest]; cur != nil && cur.file == f {
			if r.Outcome == IngestDeferred {
				cur.due = time.Now().Add(time.Duration(p.policy.RetryAfterMS) * time.Millisecond)
			} else {
				delete(p.pending, f.Digest)
			}
		}
		p.mu.Unlock()
		if p.o.OnResult != nil {
			p.o.OnResult(f, r)
		}
	}
}

// next is the queued file due first, or how long until one is due.
func (p *Packer) next() (IngestFile, time.Duration, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	var first *pendingFile
	for _, f := range p.pending {
		if first == nil || f.due.Before(first.due) {
			first = f
		}
	}
	if first == nil {
		return IngestFile{}, time.Hour, false
	}
	if wait := first.due.Sub(now); wait > 0 {
		return IngestFile{}, wait, false
	}
	return first.file, 0, true
}

// Reasons a running pack stops early and waits.
var (
	errOnBattery = errors.New("modelpack: the machine went on battery")
	errLeaseLost = errors.New("modelpack: the pack's lease ended")
)

// PackOnIngest makes one attempt to pack the proven file f. It
// never removes or changes f. It waits (IngestDeferred) while the machine
// is on battery, the disks of f's volume or the package folder's are busy,
// the lease reads held, f is open for writing elsewhere or the rates cannot
// be measured; a running pack stops and waits between batches of units when
// the machine goes on battery or its lease ends. A file a path-reading app
// uses, a file that is no safetensors or GGUF file, and one with no unit
// that gains 3 percent stay plain (IngestPlain), with OA's span record of
// f made when none exists from spans and a whole digest hashed from one
// copy of each span. Otherwise it writes the package under a temporary
// name in the package folder, checking every span as it is hashed and the
// whole digest against f.Digest and OA's span record before any later unit
// is written, renames it to its bytes digest and admits it as "packed",
// which decodes it whole and only then makes the span record. Every
// failure, a memory fault reading f included, leaves f in use, removes what
// this call wrote and is logged (IngestFailed).
func (p *Packer) PackOnIngest(ctx context.Context, f IngestFile) IngestResult {
	if p.o.Catalogue != nil {
		// An app reads another copy of the same object by path: no package
		// is built for it.
		if e, ok := p.o.Catalogue.Lookup(f.Digest); ok && e.PathReaders {
			f.PathReaders = true
		}
	}
	r := p.packOnIngest(ctx, f)
	if p.o.Catalogue == nil || (r.Outcome != IngestPlain && r.Outcome != IngestPacked) {
		return r
	}
	reps, err := p.catalogue(f, r)
	if err != nil {
		// The catalogue is OA's own record: the file stays in use as it is,
		// and the next pack of it records it again.
		p.o.Logf("modelpack: the catalogue did not record %s (%s): %v", f.Path, f.Digest, err)
		return r
	}
	r.Representations = reps
	return r
}

// catalogue records the representations of f a pack's outcome r leaves:
// the plain file, and for a packed file its admitted package.
func (p *Packer) catalogue(f IngestFile, r IngestResult) ([]Representation, error) {
	rec, ok := p.o.Records.Lookup(f.Digest)
	if !ok {
		return nil, errors.New("no span record of the object")
	}
	identity := r.plainIdentity
	if identity == "" {
		var err error
		if identity, err = identityOf(f.Path); err != nil {
			return nil, err
		}
	}
	reps := []Representation{{Kind: KindPlain, Digest: f.Digest, Size: rec.Length, Path: filepath.Clean(f.Path), Identity: identity}}
	if r.Outcome == IngestPacked {
		a := r.Admission
		reps = append(reps, Representation{Kind: KindArchive, Digest: a.Archive, Size: a.Size, Path: a.Path, Identity: a.Identity,
			Entry: a.Entry, Encodings: r.encodings})
	}
	if err := p.o.Catalogue.record(f.Digest, rec.Length, f.PathReaders, reps...); err != nil {
		return nil, err
	}
	return reps, nil
}

func (p *Packer) packOnIngest(ctx context.Context, f IngestFile) (r IngestResult) {
	defer func() {
		if r.Err != nil {
			p.o.Logf("modelpack: %s %s (%s): %s: %v", r.Outcome, f.Path, f.Digest, r.Why, r.Err)
		} else {
			p.o.Logf("modelpack: %s %s (%s): %s", r.Outcome, f.Path, f.Digest, r.Why)
		}
	}()
	if !filepath.IsAbs(f.Path) {
		return IngestResult{Outcome: IngestFailed, Why: "the file's path is not absolute", Err: ErrCorrupt}
	}
	if err := modelfiles.CheckDigest(f.Digest); err != nil {
		return IngestResult{Outcome: IngestFailed, Why: "the file's digest is malformed", Err: err}
	}
	rec, recorded := p.o.Records.Lookup(f.Digest)
	if f.PathReaders && recorded {
		return IngestResult{Outcome: IngestPlain, Why: "a path-reading app uses the model"}
	}
	if reason, ok := p.idle(ctx, f.Path); !ok {
		return IngestResult{Outcome: IngestDeferred, Why: reason, Err: context.Cause(ctx)}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	lost, release, err := p.o.Lease.TakeFree(ctx, packWorkingSet(), "packing "+filepath.Base(f.Path))
	if err != nil {
		return IngestResult{Outcome: IngestDeferred, Why: "the resource lease was not granted", Err: err}
	}
	defer release()
	go p.watch(ctx, cancel, lost)

	data, pinned, unmap, err := mapPinned(f.Path)
	if err != nil {
		if fileBusy(err) {
			return IngestResult{Outcome: IngestDeferred, Why: "another program holds the file open", Err: err}
		}
		return IngestResult{Outcome: IngestFailed, Why: "the file could not be read", Err: err}
	}
	defer unmap()
	// The pinned handle refuses other writers until unmap: the identity and
	// binding read through it are those of the bytes the pack reads.
	identity, err := fileIdentity(pinned)
	if err != nil {
		return IngestResult{Outcome: IngestFailed, Why: "the file could not be read", Err: err}
	}
	binding, err := modelfiles.FileBinding(pinned.Fd())
	if err != nil {
		// Fail open: a span record made now holds the bytes and names no
		// file; the first load proves the bytes no fill reads behind it and
		// adds the file then.
		p.o.Logf("modelpack: %s has no binding; a span record made now names no file: %v", f.Path, err)
		binding = ""
	}
	defer func() { r.plainIdentity = identity }()
	expect := &modelfiles.SpanRecord{Digest: f.Digest, Length: int64(len(data))}
	if recorded {
		if rec.Length != expect.Length {
			return IngestResult{Outcome: IngestFailed, Why: "the file's length differs from OA's record of it",
				Err: fmt.Errorf("%w: %d bytes, the record has %d", modelfiles.ErrDigest, len(data), rec.Length)}
		}
		expect.Spans = rec.Spans
	}
	return p.mapped(ctx, f, data, binding, expect)
}

// mapped decides and packs f from its mapped bytes data. A memory fault
// reading them, a volume that went away, a sector that could not be read or
// a file cut short, fails the pack (errSourceFault) and leaves the process
// running.
func (p *Packer) mapped(ctx context.Context, f IngestFile, data []byte, binding string, expect *modelfiles.SpanRecord) (r IngestResult) {
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	defer catchFault(func(err error) {
		r = IngestResult{Outcome: IngestFailed, Why: "reading the file faulted", Err: err}
	})
	if f.PathReaders {
		return p.plain(ctx, binding, data, expect, "a path-reading app uses the model")
	}
	format, tensors, err := ReadTensors(bytes.NewReader(data), int64(len(data)))
	if errors.Is(err, ErrNotWeightFile) {
		return p.plain(ctx, binding, data, expect, "not a safetensors or GGUF file")
	}
	if err != nil {
		return IngestResult{Outcome: IngestFailed, Why: "the file's tensors could not be read", Err: err}
	}
	rates, err := p.ratesFor(ctx, f.Path)
	if err != nil {
		if ctx.Err() != nil {
			return stopped(ctx, "the pack was stopped", err)
		}
		if !p.measureFailed(f.Digest) {
			return IngestResult{Outcome: IngestDeferred, Why: "this machine's rates could not be measured", Err: err}
		}
		r := p.plain(ctx, binding, data, expect, fmt.Sprintf("this machine's rates could not be measured in %d tries (%v)", p.policy.MeasureTries, err))
		if r.Outcome == IngestPlain {
			p.measureDone(f.Digest)
		}
		return r
	}
	p.measureDone(f.Digest)
	if !encodesAny(rates, tensors) {
		return p.plain(ctx, binding, data, expect, "no tensor this machine encodes faster than its disk reads")
	}
	if share := encodedShare(rates, tensors, int64(len(data))); share < p.policy.MinEncodedShare {
		return p.plain(ctx, binding, data, expect, fmt.Sprintf("tensors this machine encodes hold %.0f%% of the file, below the %.0f%% a pack needs",
			share*100, p.policy.MinEncodedShare*100))
	}
	return p.pack(ctx, f, data, binding, format, tensors, rates, expect)
}

// idle reads the power source and the disks of the volumes holding path
// and the package folder. A reading that fails counts as mains power and an
// idle disk and is logged.
func (p *Packer) idle(ctx context.Context, path string) (string, bool) {
	battery, err := p.o.Readings.OnBattery()
	if err != nil {
		p.o.Logf("modelpack: the power source could not be read, counted as mains: %v", err)
	} else if battery {
		return "the machine is on battery", false
	}
	window := time.Duration(p.policy.DiskWindowMS) * time.Millisecond
	for _, at := range []string{path, p.o.Dir} {
		busy, err := p.o.Readings.DiskBusy(ctx, at, window)
		switch {
		case ctx.Err() != nil:
			return "the pack was stopped", false
		case err != nil:
			p.o.Logf("modelpack: the disk of %s could not be read, counted as idle: %v", at, err)
		case busy > p.policy.DiskBusyMax:
			return fmt.Sprintf("the disk holding %s is %.0f%% busy", at, busy*100), false
		}
	}
	return "", true
}

// watch stops a running pack when the machine goes on battery or its lease
// ends.
func (p *Packer) watch(ctx context.Context, cancel context.CancelCauseFunc, lost <-chan struct{}) {
	t := time.NewTicker(time.Duration(p.policy.WatchEveryMS) * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-lost:
			cancel(errLeaseLost)
			return
		case <-t.C:
			if battery, err := p.o.Readings.OnBattery(); err == nil && battery {
				cancel(errOnBattery)
				return
			}
		}
	}
}

// packWorkingSet is the memory a pack holds beside the mapped file: the
// units of one batch in flight and their encodings, and the write buffer.
func packWorkingSet() int64 {
	return int64(runtime.GOMAXPROCS(0))*4*2*ChunkBytes + 8<<20
}

// measureFailed counts a failed rate measurement for the file of digest
// and reports whether it has now failed policy.MeasureTries times.
func (p *Packer) measureFailed(digest string) bool {
	p.ratesMu.Lock()
	defer p.ratesMu.Unlock()
	p.unmeasured[digest]++
	return p.unmeasured[digest] >= p.policy.MeasureTries
}

// measureDone forgets the failed measurements of the file of digest.
func (p *Packer) measureDone(digest string) {
	p.ratesMu.Lock()
	defer p.ratesMu.Unlock()
	delete(p.unmeasured, digest)
}

// ratesFor is the machine's rates, measured once on path's volume when the
// options give none. A measurement that fails is measured again on the
// next pack.
func (p *Packer) ratesFor(ctx context.Context, path string) (Rates, error) {
	p.ratesMu.Lock()
	defer p.ratesMu.Unlock()
	if p.rates.Disk > 0 {
		return p.rates, nil
	}
	r, err := measureRates(ctx, path, 4*time.Second)
	if err != nil {
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		return Rates{}, err
	}
	p.rates = r
	return r, nil
}

// encodesAny reports a tensor of a dtype rates encode.
func encodesAny(rates Rates, tensors []Tensor) bool {
	for _, t := range tensors {
		if rates.encodes(t.DType) {
			return true
		}
	}
	return false
}

// encodedShare is the share of a file of size bytes held by tensors of a
// type rates encode, as the file's header lists them.
func encodedShare(rates Rates, tensors []Tensor, size int64) float64 {
	if size <= 0 {
		return 0
	}
	var n int64
	for _, t := range tensors {
		if rates.encodes(t.DType) {
			n += t.Length
		}
	}
	return float64(n) / float64(size)
}

// plain keeps the file plain and makes OA's span record of it when none
// exists, from bytes this call hashes against the proven digest. The record
// names binding, the file the ingest holds against writing, so its first
// load is lent as a recorded one; "" names no file.
func (p *Packer) plain(ctx context.Context, binding string, data []byte, expect *modelfiles.SpanRecord, reason string) IngestResult {
	if ctx.Err() != nil {
		return stopped(ctx, "the pack was stopped", ctx.Err())
	}
	if expect.Spans != nil {
		return IngestResult{Outcome: IngestPlain, Why: reason}
	}
	got, whole, err := hashOnce(ctx, data)
	if err != nil {
		if ctx.Err() != nil {
			return stopped(ctx, "the span record was not made", err)
		}
		return IngestResult{Outcome: IngestFailed, Why: "the span record was not made", Err: err}
	}
	if whole != expect.Digest {
		return IngestResult{Outcome: IngestFailed, Why: "the file holds other bytes than its download proved",
			Err: fmt.Errorf("%w: %s hashes to %s", modelfiles.ErrDigest, expect.Digest, whole)}
	}
	rec := modelfiles.SpanRecord{Digest: expect.Digest, Length: expect.Length, Spans: got}
	if binding != "" {
		rec.Bindings = []string{binding}
	}
	if err := p.o.Records.Put(ctx, rec); err != nil {
		return IngestResult{Outcome: IngestFailed, Why: "the span record could not be written", Err: err}
	}
	return IngestResult{Outcome: IngestPlain, Why: reason}
}

// hashOnce is the hex SHA-256 of each modelfiles.ChunkSize span of b and
// the "sha256:" digest of the whole of b. Each span is copied once into a
// private buffer and both digests read that copy, so they describe the same
// bytes even where nothing keeps b from changing. It checks ctx between
// spans, and a memory fault reading b is errSourceFault.
func hashOnce(ctx context.Context, b []byte) (spans []string, whole string, err error) {
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	defer catchFault(func(e error) { spans, whole, err = nil, "", e })
	buf := make([]byte, min(len(b), modelfiles.ChunkSize))
	h := sha256.New()
	spans = []string{}
	for at := 0; at < len(b); at += modelfiles.ChunkSize {
		if ctx.Err() != nil {
			return nil, "", context.Cause(ctx)
		}
		n := copy(buf, b[at:min(at+modelfiles.ChunkSize, len(b))])
		var sum [sha256.Size]byte
		var wg sync.WaitGroup
		wg.Go(func() { sum = sha256.Sum256(buf[:n]) })
		h.Write(buf[:n])
		wg.Wait()
		spans = append(spans, hex.EncodeToString(sum[:]))
	}
	return spans, digestfmt.Hex(h.Sum(nil)), nil
}

// stopped is the outcome of a pack its context ended: deferred when the
// machine went on battery or the lease ended, failed otherwise.
func stopped(ctx context.Context, reason string, err error) IngestResult {
	cause := context.Cause(ctx)
	if errors.Is(cause, errOnBattery) || errors.Is(cause, errLeaseLost) {
		return IngestResult{Outcome: IngestDeferred, Why: reason, Err: cause}
	}
	if cause != nil {
		err = cause
	}
	return IngestResult{Outcome: IngestFailed, Why: reason, Err: err}
}

// measureRates is MeasureRates; a test makes it fail.
var measureRates = MeasureRates

// errNothingGained ends a pack whose units all stay stored.
var errNothingGained = errors.New("modelpack: no unit gains 3 percent")

// ctxWriter refuses writes once its context ends.
type ctxWriter struct {
	ctx context.Context
	w   io.Writer
}

func (c ctxWriter) Write(b []byte) (int, error) {
	if c.ctx.Err() != nil {
		return 0, context.Cause(c.ctx)
	}
	n, err := c.w.Write(b)
	if afterPackWrite != nil {
		afterPackWrite(c.ctx)
	}
	return n, err
}

// afterPackWrite, when not nil, runs after each write to a package under
// way; a test stops the pack there.
var afterPackWrite func(ctx context.Context)

// pack writes f's package, renames it to its bytes digest and admits it.
func (p *Packer) pack(ctx context.Context, f IngestFile, data []byte, binding string, format string, tensors []Tensor, rates Rates, expect *modelfiles.SpanRecord) IngestResult {
	if p.o.CheckSpace != nil {
		// A package is at most the plain file's size and the archive's
		// index; the floor is checked before any byte is written.
		if err := p.o.CheckSpace(p.o.Dir, int64(len(data))+archiveIndexAllowance(len(data))); err != nil {
			return IngestResult{Outcome: IngestDeferred, Why: "the package folder's disk is near its floor", Err: err}
		}
	}
	tmp, err := os.CreateTemp(p.o.Dir, packTemp+"*")
	if err != nil {
		return IngestResult{Outcome: IngestFailed, Why: "the package could not be created", Err: err}
	}
	written := false
	defer func() {
		if !written {
			//unchecked: closing this call's own partial package, which is removed next
			tmp.Close()
			//unchecked: removing this call's own partial package; the pack's error is what the caller is told
			os.Remove(tmp.Name())
		}
	}()
	h := sha256.New()
	out := bufio.NewWriterSize(ctxWriter{ctx: ctx, w: io.MultiWriter(tmp, h)}, 4<<20)
	keep := func(a ModelArchive) error {
		for _, c := range a.Files[0].Index.Chunks {
			if c.Encoding != EncodingStored {
				return nil
			}
		}
		return errNothingGained
	}
	name := filepath.Base(f.Path)
	if checkArchivePath(name) != nil {
		name = "model." + format
	}
	src := ArchiveSource{Path: name, Data: data, WeightFormat: format, Tensors: tensors, Expect: expect}
	// No span record is put here: the packed admission writes it once its
	// whole decode of the package hashes to f.Digest (Admit).
	archive, err := writeZip(ctx, out, []ArchiveSource{src}, rates, nil, keep)
	if errors.Is(err, errNothingGained) {
		return p.plain(ctx, binding, data, expect, "no unit gains 3 percent")
	}
	if err == nil {
		err = out.Flush()
	}
	if err == nil {
		err = tmp.Sync()
	}
	if err != nil {
		if ctx.Err() != nil {
			return stopped(ctx, "the pack was stopped", err)
		}
		if errors.Is(err, modelfiles.ErrDigest) {
			return IngestResult{Outcome: IngestFailed, Why: "the bytes packed differ from the proven file", Err: err}
		}
		return IngestResult{Outcome: IngestFailed, Why: "the package could not be written", Err: err}
	}
	if err := tmp.Close(); err != nil {
		return IngestResult{Outcome: IngestFailed, Why: "the package could not be written", Err: err}
	}
	written = true
	return p.admit(ctx, f, tmp.Name(), h, archive)
}

// admit renames the written package at tmp to its bytes digest and admits
// it as packed. A package this call put in place and could not admit is
// removed.
func (p *Packer) admit(ctx context.Context, f IngestFile, tmp string, h hash.Hash, archive ModelArchive) IngestResult {
	bytesDigest := digestfmt.Hex(h.Sum(nil))
	final := filepath.Join(p.o.Dir, strings.TrimPrefix(bytesDigest, digestfmt.Prefix)+".oa.zip")
	opts := AdmitOptions{Object: f.Digest, Archive: bytesDigest, Packed: true}
	err := noreplace.RenameNew(tmp, final)
	if errors.Is(err, fs.ErrExist) {
		// The same bytes were packed before: admit the package in place. One
		// that no longer hashes to its name is OA's own damaged package, and
		// this call's package replaces it.
		adm, aerr := Admit(ctx, p.o.Admissions, p.o.Records, final, opts)
		if aerr == nil || !errors.Is(aerr, errOtherBytes) || ctx.Err() != nil {
			//unchecked: removing this call's own package, the same bytes as the one in place
			os.Remove(tmp)
			if aerr != nil {
				return admitFailed(ctx, aerr)
			}
			return packed(final, adm, archive)
		}
		p.o.Logf("modelpack: replacing the damaged package %s: %v", final, aerr)
		if err = os.Remove(final); err == nil {
			err = noreplace.RenameNew(tmp, final)
		}
	}
	if err != nil {
		//unchecked: removing this call's own package that could not be put in place
		os.Remove(tmp)
		return IngestResult{Outcome: IngestFailed, Why: "the package could not be put in place", Err: err}
	}
	adm, err := Admit(ctx, p.o.Admissions, p.o.Records, final, opts)
	if err != nil {
		//unchecked: removing this call's own package, which was not admitted
		os.Remove(final)
		return admitFailed(ctx, err)
	}
	return packed(final, adm, archive)
}

// admitFailed is the outcome of a package Admit refused.
func admitFailed(ctx context.Context, err error) IngestResult {
	if ctx.Err() != nil {
		return stopped(ctx, "the package was not admitted", err)
	}
	return IngestResult{Outcome: IngestFailed, Why: "the package was not admitted", Err: err}
}

// packed is the outcome of a package admitted at final.
func packed(final string, adm Admission, archive ModelArchive) IngestResult {
	encoded := 0
	for _, c := range archive.Files[0].Index.Chunks {
		if c.Encoding != EncodingStored {
			encoded++
		}
	}
	return IngestResult{Outcome: IngestPacked, Why: fmt.Sprintf("%d units encoded", encoded), Package: final, Admission: adm, EncodedUnits: encoded,
		encodings: encodingsOf(archive.Files[0])}
}

// archiveIndexAllowance bounds what an archive of an n-byte file adds
// beside the file's bytes: the index's unit and span entries, the zip
// headers and the 64 KiB alignment of each entry.
func archiveIndexAllowance(n int) int64 {
	units := int64(n)/ChunkBytes + 1
	return units*256 + 4<<20
}
