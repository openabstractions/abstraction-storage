package modelpack

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/openabstractions/abstraction-storage/go/modelfiles"
)

// Loading from packages (rulings 2026-11-22 §2, "Decoding devices",
// "Loans", amendment to loading ruling A4; INF-MP17). A provider host asks
// OA's catalogue which representation of a model file to load, fills a
// section from an admitted package with no hash on the way, lends it, and
// proves it afterwards at idle priority. A proven fill is reported back to
// the catalogue, which the runtime settles. A file an engine reads by path
// stays plain, and the catalogue records it as read by path.

// StoreFolders are the folders of OA's model store under its Root: span
// records, admissions, the catalogue and the packages OA wrote. The runtime
// keeps one under its private state (INF-MP15), and provider hosts load
// through it.
type StoreFolders struct {
	Root, Spans, Admissions, Catalogue, Packages string
}

// Folders names the store's folders under root.
func Folders(root string) StoreFolders {
	return StoreFolders{Root: root, Spans: filepath.Join(root, "spans"), Admissions: filepath.Join(root, "admissions"),
		Catalogue: filepath.Join(root, "catalogue"), Packages: filepath.Join(root, "packages")}
}

// ErrNoStore: the model store has no catalogue folder yet, as before the
// runtime first packed or recorded a file. Every model loads from its plain
// file.
var ErrNoStore = errors.New("modelpack: no model store")

// LoaderOptions configure a Loader. Name is the loader's name in log
// lines. Profile names its decode policy (INF-MP14); Device is the decoding
// device, nil when the machine has none, and Missing says why. Conditions
// are the policy's readings and the proof's power reading; nil reads the
// machine. Workers bound a fill's decoders and a restore's. CheckSpace,
// when set, is asked for a plain file's size on its folder's volume before
// RestorePlain writes it. Logf defaults to log.Printf. Context is the
// loader owner's lifetime: it bounds the proofs behind loads and the
// records they write; OpenLoader refuses nil.
type LoaderOptions struct {
	Context    context.Context
	Name       string
	Profile    string
	Device     FixedDevice
	Missing    error
	Conditions Conditions
	Workers    int
	CheckSpace func(dir string, n int64) error
	Logf       func(string, ...any)
}

// Loader loads model files from OA's model store for one provider host.
type Loader struct {
	o          LoaderOptions
	records    *modelfiles.SpanRecords
	admissions *Admissions
	catalogue  *Catalogue
	choice     *DeviceChoice

	mu         sync.Mutex
	distrusted map[string]string
	pending    map[string]pendingProof
	proving    chan struct{}
	proofs     sync.WaitGroup
	// restoring runs one RestorePlain at a time.
	restoring sync.Mutex
}

// OpenLoader opens the model store under root, an absolute folder private
// to this account, for loading. A store whose catalogue folder does not
// exist is ErrNoStore: the loader creates no store, the runtime does. The
// catalogue is opened with KeepPlain, so a provider host removes no file.
func OpenLoader(root string, o LoaderOptions) (*Loader, error) {
	if !filepath.IsAbs(root) {
		return nil, errors.New("modelpack: the model store must be an absolute path")
	}
	if o.Context == nil {
		return nil, errors.New("modelpack: the loader needs its owner's context, which bounds its proofs and records")
	}
	if o.Logf == nil {
		o.Logf = log.Printf
	}
	if o.Name == "" {
		o.Name = "loader"
	}
	f := Folders(filepath.Clean(root))
	st, err := os.Lstat(f.Catalogue)
	if errors.Is(err, fs.ErrNotExist) {
		if root, rootErr := os.Lstat(f.Root); rootErr == nil && !root.IsDir() {
			return nil, fmt.Errorf("modelpack: store root %s is not a folder", f.Root)
		} else if rootErr != nil && !errors.Is(rootErr, fs.ErrNotExist) {
			return nil, rootErr
		}
		return nil, fmt.Errorf("%w at %s", ErrNoStore, f.Root)
	}
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("modelpack: catalogue %s is not a folder", f.Catalogue)
	}
	records, err := modelfiles.OpenSpanRecords(f.Spans)
	if err != nil {
		return nil, err
	}
	admissions, err := OpenAdmissions(f.Admissions)
	if err != nil {
		return nil, err
	}
	catalogue, err := OpenCatalogue(CatalogueOptions{Context: o.Context, Dir: f.Catalogue, KeepPlain: true, Logf: o.Logf})
	if err != nil {
		return nil, err
	}
	missing := o.Missing
	if o.Device == nil && missing == nil {
		missing = errors.New("no decoding device is open")
	}
	return &Loader{o: o, records: records, admissions: admissions, catalogue: catalogue,
		choice:     &DeviceChoice{Policy: DecodePolicyFor(o.Profile), Device: o.Device, Missing: missing, Conditions: o.Conditions, Logf: o.Logf},
		distrusted: map[string]string{}, proving: make(chan struct{}, 1)}, nil
}

// ProvenHere reports whether package r of object was proven on this
// computer: a fill of it was proven (FillProven), or its admission decoded
// the whole object here and hashed it against the object's digest, as OA's
// own pack and a decoding admission do. A vouched package, never decoded
// here, is not.
func (l *Loader) ProvenHere(r Representation, object string) bool {
	if r.Damaged {
		return false
	}
	if r.FillProven {
		return true
	}
	a, ok := l.admissions.Lookup(r.Digest, object)
	return ok && (a.How == AdmittedPacked || a.How == AdmittedDecoded)
}

// Catalogue is the store's catalogue, opened with KeepPlain.
func (l *Loader) Catalogue() *Catalogue { return l.catalogue }

// Package is the admitted package to fill object from, for an engine that
// receives its bytes as a loan. It logs why there is none: no catalogue
// entry, no admitted package, or a package whose proof found other bytes in
// this process. The caller then loads the plain file.
func (l *Loader) Package(object string) (Representation, bool) {
	e, ok := l.catalogue.Lookup(object)
	if !ok {
		l.o.Logf("%s: %s loads from its plain file: OA's catalogue holds no entry of it", l.o.Name, object)
		return Representation{}, false
	}
	if !e.Has(KindArchive) {
		l.o.Logf("%s: %s loads from its plain file: OA holds no package of it", l.o.Name, object)
		return Representation{}, false
	}
	r, ok := l.catalogue.Choose(l.admissions, object, false)
	if !ok || r.Kind != KindArchive {
		l.o.Logf("%s: %s loads from its plain file: its package is gone, changed or not admitted", l.o.Name, object)
		return Representation{}, false
	}
	l.mu.Lock()
	why, distrusted := l.distrusted[r.Digest]
	l.mu.Unlock()
	if distrusted {
		l.o.Logf("%s: %s loads from its plain file: its package %s failed a proof (%s)", l.o.Name, object, r.Digest, why)
		return Representation{}, false
	}
	return r, true
}

// Fill places object's bytes from the admitted package r in a new section
// with no hash on the way (FillAdmitted), choosing the decoder by the
// loader's decode policy. length is the object's length the caller counted
// the section's memory at; an index of another length is refused before a
// section exists. The section reports Proven false until Prove has passed.
// release is called exactly once, as FillAdmitted calls it.
func (l *Loader) Fill(ctx context.Context, r Representation, object string, length int64, release func()) (*modelfiles.Section, FillReport, error) {
	var report FillReport
	s, err := FillAdmitted(ctx, l.admissions, l.records, r.Digest, object,
		FillOptions{Workers: l.o.Workers, Choice: l.choice, Release: release, Report: &report, Length: length, Fed: !l.ProvenHere(r, object)})
	return s, report, err
}

// Region opens the admitted package r as a region of its file when its
// entry holds stored units alone, on a local volume, for a file-fd loan
// with no fill (AdmittedRegion). An encoded entry is ErrEncoded, a package
// on another volume ErrNotLocal, and an object with no span record
// ErrUnrecorded: the caller fills a section instead. The caller calls
// ProveRegion when it lends the region.
func (l *Loader) Region(r Representation, object string) (Region, error) {
	return AdmittedRegion(l.admissions, l.records, r.Digest, object)
}

// ProveRegion proves a region of package r lent as a file-fd loan, after
// the loan, at idle priority, as Prove proves a section (amended A4): the
// package is checked against its admission and its entry hashed whole from
// disk on one background-mode worker, one proof at a time, every span and
// the object against the digests. On battery the proof waits for the next
// loan. A proven region is reported to the catalogue (FillProven); other
// bytes mark the package damaged (MarkDamaged), and damaged is called, so
// the caller restarts the region's borrowers on a fill from the plain file.
func (l *Loader) ProveRegion(r Representation, object string, damaged func(error)) {
	l.proofs.Add(1)
	go func() {
		defer l.proofs.Done()
		if battery, err := l.conditions().OnBattery(); err == nil && battery {
			l.o.Logf("%s: the proof of the region of %s in package %s waits for mains power; the next loan proves it", l.o.Name, object, r.Digest)
			return
		}
		l.queue(pendingProof{r: r, object: object, told: damagedOnly(damaged)}, false)
		if l.claim() {
			l.provePending()
		}
	}()
}

// Prove proves s, filled from the package r, after its loan, at idle
// priority, one proof at a time (amended A4, INF-MS10). The caller calls it
// before it lends s: it holds s until the proof ends, so an engine that
// copies the bytes and releases them leaves the proof its section. On
// battery the proof is deferred to the next fill and s is let go. While
// another proof runs, s is let go at once and the package waits for a proof
// from disk, which runs once the running proof ends (provePending). A
// proven fill is reported to the catalogue (FillProven). Bytes of another
// digest mark the package damaged in the catalogue (MarkDamaged), which
// passes it over from then on, and damaged is called with the error, so the
// caller restarts the section's borrowers on a fill from the plain file.
func (l *Loader) Prove(s *modelfiles.Section, r Representation, damaged func(error)) {
	l.ProveTold(s, r, damagedOnly(damaged))
}

// ProofOutcome is how the proof of one section ended, as ProveTold tells it.
type ProofOutcome int

const (
	// ProofProven: every byte of the section matched the object's digest.
	ProofProven ProofOutcome = iota + 1
	// ProofDamaged: the package holds other bytes; it is marked damaged.
	ProofDamaged
	// ProofDeferred: the machine runs from its battery; the next fill
	// proves the package.
	ProofDeferred
	// ProofQueued: another proof was running, the section was let go, and
	// the package is proved from disk after it. A later ProofDamaged may
	// follow from that proof.
	ProofQueued
	// ProofReadFailed: a read the operating system failed proves nothing.
	ProofReadFailed
	// ProofStopped: the proof ended without a verdict for another reason.
	ProofStopped
	// ProofCopyDamaged: the section's bytes in memory differ while the
	// package decodes from disk to the object. The package stays good, its
	// fill stays unproven, and the section is damaged; the next fill reads
	// the package again and is checked again.
	ProofCopyDamaged
)

// damagedOnly is a ProveTold callback that hears ProofDamaged alone.
func damagedOnly(damaged func(error)) func(ProofOutcome, error) {
	return func(o ProofOutcome, err error) {
		if o == ProofDamaged && damaged != nil {
			damaged(err)
		}
	}
}

// ProveTold is Prove that tells told how the section's proof ended, once
// for the section's own proof: ProofProven, ProofDamaged, ProofDeferred,
// ProofQueued, ProofReadFailed or ProofStopped. After ProofQueued, the
// proof from disk calls told again only with ProofDamaged.
func (l *Loader) ProveTold(s *modelfiles.Section, r Representation, told func(ProofOutcome, error)) {
	release, err := s.Hold()
	if err != nil {
		l.o.Logf("%s: the section of %s was freed before its proof; the next fill proves it", l.o.Name, s.Digest())
		told(ProofStopped, err)
		return
	}
	l.proofs.Add(1)
	go func() {
		defer l.proofs.Done()
		if battery, err := l.conditions().OnBattery(); err == nil && battery {
			release()
			l.o.Logf("%s: the proof of %s from package %s waits for mains power; the next fill proves it", l.o.Name, s.Digest(), r.Digest)
			told(ProofDeferred, nil)
			return
		}
		if !l.ProvenHere(r, s.Digest()) {
			l.checkFirstMeeting(s, r, release, told)
			return
		}
		// No proof waits holding its section: one that finds a proof
		// running lets the section go and is proved from disk after it.
		select {
		case l.proving <- struct{}{}:
		default:
			release()
			told(ProofQueued, nil)
			l.queue(pendingProof{r: r, object: s.Digest(), told: damagedOnly(func(err error) { told(ProofDamaged, err) })}, true)
			if l.claim() {
				l.provePending()
			}
			return
		}
		err := proveIdle(l.o.Context, s)
		release()
		l.settleProof(r, s.Digest(), err, s, told)
		l.provePending()
	}()
}

// checkFirstMeeting checks section s, filled from package r never proven on
// this computer, on the bytes its fill placed, with no proof slot and no
// read from disk: every span against the index and the whole object against
// its digest (Section.Check, which answers the hash workers that ran beside
// the fill). When
// they match, the span record is written and the catalogue marks the fill
// proven. When the bytes differ, the package is decoded whole from disk
// against the object's digest before anything is marked: a package that
// decodes to other bytes is damaged (ProofDamaged), and a package that
// decodes to the object leaves the copy in memory as the damage
// (ProofCopyDamaged): the span record is written, and the fill stays
// unproven, so the next fill is checked again. release ends the caller's
// hold on s.
func (l *Loader) checkFirstMeeting(s *modelfiles.Section, r Representation, release func(), told func(ProofOutcome, error)) {
	object := s.Digest()
	err := s.Check(l.o.Context)
	release()
	if err == nil || !errors.Is(err, modelfiles.ErrDigest) {
		l.settleProof(r, object, err, s, told)
		return
	}
	l.o.Logf("%s: the first fill of %s from package %s differs from its index (%v); the package is decoded from disk before it is marked", l.o.Name, object, r.Digest, err)
	a, derr := admittedFile(l.admissions, l.records, r.Digest, object)
	if derr == nil {
		derr = RestoreFile(l.o.Context, io.Discard, a, l.o.Workers)
	}
	if derr != nil {
		l.settleProof(r, object, derr, diskProof(object), told)
		return
	}
	if _, ok := l.records.Lookup(object); !ok {
		if err := l.records.Put(l.o.Context, modelfiles.SpanRecord{Digest: object, Length: a.Index.Length, Spans: a.Index.Spans}); err != nil {
			l.o.Logf("%s: the span record of %s was not written: %v", l.o.Name, object, err)
		}
	}
	l.o.Logf("%s: package %s decodes to %s from disk, and this computer's fill of it placed other bytes: a fault in the fill path; the copy is filled again and checked again", l.o.Name, r.Digest, object)
	told(ProofCopyDamaged, err)
}

// pendingProof is a package a fill was lent from while another proof ran.
type pendingProof struct {
	r      Representation
	object string
	told   func(ProofOutcome, error)
}

// queue keeps p for the proof from disk; a package already waiting is
// kept once. busy logs that it waits for another proof.
func (l *Loader) queue(p pendingProof, busy bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.pending == nil {
		l.pending = map[string]pendingProof{}
	}
	key := p.r.Digest + " " + p.object
	if _, ok := l.pending[key]; !ok && busy {
		l.o.Logf("%s: another proof runs; package %s of %s is proved from disk after it", l.o.Name, p.r.Digest, p.object)
	}
	l.pending[key] = p
}

// claim takes the proving slot when it is free.
func (l *Loader) claim() bool {
	select {
	case l.proving <- struct{}{}:
		return true
	default:
		return false
	}
}

// provePending runs with the proving slot held: it proves each waiting
// package from disk, one at a time, then gives the slot back. A package
// queued after the last check is proved by whoever takes the slot next,
// this call included.
func (l *Loader) provePending() {
	for {
		l.mu.Lock()
		var next pendingProof
		var key string
		for k, p := range l.pending {
			key, next = k, p
			break
		}
		if key != "" {
			delete(l.pending, key)
		}
		l.mu.Unlock()
		if key == "" {
			<-l.proving
			l.mu.Lock()
			more := len(l.pending) > 0
			l.mu.Unlock()
			if more && l.claim() {
				continue
			}
			return
		}
		if battery, err := l.conditions().OnBattery(); err == nil && battery {
			l.o.Logf("%s: the proof of package %s waits for mains power; the next fill proves it", l.o.Name, next.r.Digest)
			continue
		}
		err := l.proveFromDisk(next.r, next.object)
		l.settleProof(next.r, next.object, err, diskProof(next.object), next.told)
	}
}

// diskProof is the proof of an object a whole decode of its package
// hashed, reported to the catalogue as a proven section is.
type diskProof string

func (d diskProof) Proven() bool   { return true }
func (d diskProof) Digest() string { return string(d) }

// proveFromDisk decodes the admitted package r of object whole, on one
// worker of a thread in the platform's background mode, checking every span
// and the whole object as Restore does, and writes OA's span record of the
// object when none exists. The package file is checked against its
// admission first, as FillAdmitted checks it.
func (l *Loader) proveFromDisk(r Representation, object string) error {
	done := BackgroundThread()
	defer done()
	a, err := admittedFile(l.admissions, l.records, r.Digest, object)
	if err != nil {
		return err
	}
	if err := RestoreFile(l.o.Context, io.Discard, a, 1); err != nil {
		return err
	}
	if _, ok := l.records.Lookup(object); !ok {
		if err := l.records.Put(l.o.Context, modelfiles.SpanRecord{Digest: object, Length: a.Index.Length, Spans: a.Index.Spans}); err != nil {
			l.o.Logf("%s: the span record of %s was not written: %v", l.o.Name, object, err)
		}
	}
	return nil
}

// settleProof reports one proof's outcome: a proven fill to the catalogue,
// or other bytes as a damaged package and its borrowers' restart. A read the
// operating system failed (a device not ready, a volume that went away)
// proves nothing either way: the next fill proves the package again.
func (l *Loader) settleProof(r Representation, object string, err error, proven ProvenSection, told func(ProofOutcome, error)) {
	if told == nil {
		told = func(ProofOutcome, error) {}
	}
	switch {
	case err != nil && osReadFailed(err):
		l.o.Logf("%s: the proof of %s from package %s did not finish: a read failed: %v; the next fill proves it", l.o.Name, object, r.Digest, err)
		told(ProofReadFailed, err)
	case err == nil:
		if _, err := l.catalogue.FillProven(r.Digest, proven); err != nil {
			l.o.Logf("%s: the proven fill of %s from package %s is not recorded: %v", l.o.Name, object, r.Digest, err)
		}
		told(ProofProven, nil)
	case errors.Is(err, modelfiles.ErrDigest) || errors.Is(err, ErrCorrupt):
		l.mu.Lock()
		l.distrusted[r.Digest] = err.Error()
		l.mu.Unlock()
		if err := l.catalogue.MarkDamaged(r.Digest, object); err != nil {
			l.o.Logf("%s: package %s is not marked damaged in the catalogue: %v", l.o.Name, r.Digest, err)
		}
		l.o.Logf("%s: %v; package %s is passed over, and the section's borrowers restart on the plain file", l.o.Name, err, r.Digest)
		told(ProofDamaged, err)
	default:
		l.o.Logf("%s: the proof of %s from package %s did not finish: %v; the next fill proves it", l.o.Name, object, r.Digest, err)
		told(ProofStopped, err)
	}
}

// ReadsByPath records that engine reads object at path by its path, of
// size bytes: the plain file stays and no package of the object is built
// (INF-MP16, "Path readers are sticky"). It logs when OA holds a package
// the engine passes over, and writes the catalogue only when the entry does
// not say so yet.
func (l *Loader) ReadsByPath(object, path string, size int64, engine string) {
	e, ok := l.catalogue.Lookup(object)
	if ok && e.Has(KindArchive) {
		l.o.Logf("%s: %s loads from its plain file: %s reads it by path", l.o.Name, object, engine)
	}
	if ok && e.PathReaders {
		for _, r := range e.Representations {
			if r.Kind == KindPlain && filepath.Clean(r.Path) == filepath.Clean(path) {
				return
			}
		}
	}
	if err := l.catalogue.RecordPathRead(path, object, size); err != nil {
		l.o.Logf("%s: %s read by path is not recorded: %v", l.o.Name, object, err)
	}
}

// Wait waits for the proofs running now.
func (l *Loader) Wait() { l.proofs.Wait() }

func (l *Loader) conditions() Conditions {
	if l.o.Conditions != nil {
		return l.o.Conditions
	}
	return SystemConditions()
}

// proveIdle runs s's proof on a thread in the platform's background mode.
func proveIdle(ctx context.Context, s *modelfiles.Section) error {
	done := BackgroundThread()
	defer done()
	return s.Prove(ctx)
}

// osReadFailed reports an operating system error in err's chain, as a unit
// reader wraps it inside ErrCorrupt.
func osReadFailed(err error) bool {
	var errno syscall.Errno
	var path *fs.PathError
	return errors.As(err, &errno) || errors.As(err, &path)
}

// Packaged lists the objects the store holds as admitted packages a loader
// fills from now (Catalogue.Packaged). Setup counts a picture model file
// held this way as placed (INF-MP16, "Listing").
func (l *Loader) Packaged() ([]string, error) { return l.catalogue.Packaged(l.admissions) }
