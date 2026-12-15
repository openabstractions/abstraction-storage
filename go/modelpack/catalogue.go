package modelpack

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/openabstractions/abstraction-identity/fileid"
	"github.com/openabstractions/abstraction-identity/go/privatedir"
	"github.com/openabstractions/abstraction-identity/go/recordfile"
	digestfmt "github.com/openabstractions/abstraction-storage/go/digest"
	"github.com/openabstractions/abstraction-storage/go/layout"
	"github.com/openabstractions/abstraction-storage/go/modelfiles"
)

// Catalogue representations (rulings 2026-11-22 §2, "Store and catalogue";
// INF-MP16). A model file this machine holds is one entry, bound to the
// decoded object's digest, with one or more representations of that object:
// the plain file, and an admitted package. Each representation has its own
// bytes digest. Loaders choose a representation (Choose); fit, router
// aliases, rights and the person see the one model file.

// Representation kinds, as the model contract's catalogue names them.
const (
	// KindPlain is the decoded file itself: its bytes digest is the
	// object's.
	KindPlain = "plain"
	// KindArchive is an admitted OA model archive holding the object.
	KindArchive = "oa-archive"
)

// Representation is one way this machine holds an object: its Kind, its
// bytes Digest and Size, the absolute Path of the file, and the file's
// Identity (volume, file ID and last-write time) when it was recorded. An
// archive also names the Entry holding the object and the Encodings its
// units use beside stored, FillProven says a fill of it was proven
// bit-exact against the object's digest once (FillProven), and Damaged says
// a later proof of a fill from it found other bytes (MarkDamaged,
// MarkPlainDamaged).
type Representation struct {
	Kind       string   `json:"kind"`
	Digest     string   `json:"digest"`
	Size       int64    `json:"size"`
	Path       string   `json:"path"`
	Identity   string   `json:"identity"`
	Entry      string   `json:"entry,omitempty"`
	Encodings  []string `json:"encodings,omitempty"`
	FillProven bool     `json:"fill_proven,omitempty"`
	Damaged    bool     `json:"damaged,omitempty"`
}

// CatalogueEntry is one model file this machine holds: the decoded Object's
// "sha256:" digest and Length, whether an app that reads model files by
// path uses it (PathReaders), and its Representations.
type CatalogueEntry struct {
	Object          string           `json:"object"`
	Length          int64            `json:"length"`
	PathReaders     bool             `json:"path_readers"`
	Representations []Representation `json:"representations"`
}

// Has reports a representation of kind in the entry.
func (e CatalogueEntry) Has(kind string) bool {
	return slices.ContainsFunc(e.Representations, func(r Representation) bool { return r.Kind == kind })
}

type catalogueFile struct {
	Version int `json:"version"`
	CatalogueEntry
}

// maxCatalogueBytes bounds one entry's file, and maxRepresentations its
// list; the oldest plain copies leave first.
const (
	maxCatalogueBytes  = 64 << 10
	maxRepresentations = 16
)

// catalogueTemp starts the name of an entry put is still writing.
const catalogueTemp = ".entry-"

// CatalogueOptions configure a Catalogue. Dir is the absolute folder,
// private to this account, its entries are kept in. Policy defaults to
// DefaultPackPolicy; its ReplacePlain says every loader of OA's chooses a
// representation, so a plain file may leave once a package's fill is
// proven. PathReaders, when not nil, is asked at that moment whether an app
// reads the plain file at path by path; nil counts every path as read.
// KeepPlain opens the catalogue a provider host loads through: it records
// proven fills and removes no file, and the runtime's catalogue settles
// them (Settle). Logf defaults to log.Printf.
type CatalogueOptions struct {
	Dir         string
	Policy      *PackPolicy
	PathReaders func(path string) bool
	KeepPlain   bool
	// Admissions, when not nil, are the admissions a loader checks an
	// archive against: the settle pass then counts a proven archive only
	// while a loader could choose it (Choose). The runtime passes its own.
	Admissions *Admissions
	Logf       func(string, ...any)
	// Context is the catalogue owner's lifetime: a write that meets a file
	// another program holds waits until it ends. OpenCatalogue refuses nil.
	Context context.Context
}

// Catalogue is this machine's catalogue of model representations, one file
// per object digest in the provider host's private state (INF-MP16).
type Catalogue struct {
	o      CatalogueOptions
	policy PackPolicy
	mu     sync.Mutex
	// kept holds each cause a damaged file was kept for, logged once.
	kept sync.Map
}

// logKept logs that a damaged file was kept, once per file and cause.
func (c *Catalogue) logKept(path string, err error, format string, args ...any) {
	if _, told := c.kept.LoadOrStore(path+"\x00"+err.Error(), true); !told {
		c.o.Logf(format, args...)
	}
}

// OpenCatalogue opens, and creates when needed, the catalogue folder through
// privatedir, and removes the partly written entries a killed writer left.
func OpenCatalogue(o CatalogueOptions) (*Catalogue, error) {
	if !filepath.IsAbs(o.Dir) {
		return nil, errors.New("modelpack: the catalogue folder must be an absolute path")
	}
	if o.Context == nil {
		return nil, errors.New("modelpack: the catalogue needs its owner's context, which bounds a write to a file another program holds")
	}
	policy := DefaultPackPolicy()
	if o.Policy != nil {
		if err := o.Policy.check(); err != nil {
			return nil, err
		}
		policy = *o.Policy
	}
	if o.Logf == nil {
		o.Logf = log.Printf
	}
	if err := privatedir.Ensure(o.Dir); err != nil {
		return nil, fmt.Errorf("modelpack: the catalogue folder: %w", err)
	}
	o.Dir = filepath.Clean(o.Dir)
	c := &Catalogue{o: o, policy: policy}
	// Another process may be writing an entry now: its partly written file
	// is removed only under the folder's lock, which that writer holds.
	unlock, err := c.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	stale, err := filepath.Glob(filepath.Join(o.Dir, catalogueTemp+"*"))
	if err != nil {
		return nil, err
	}
	for _, p := range stale {
		if err := os.Remove(p); err != nil {
			o.Logf("modelpack: a partly written catalogue entry stays, it could not be removed: %v", err)
		}
	}
	return c, nil
}

// path names the file of the entry of object.
func (c *Catalogue) path(object string) (string, error) {
	if !digestfmt.Valid(object) {
		return "", fmt.Errorf("modelpack: catalogue entry %q: not a sha256 digest", object)
	}
	return filepath.Join(c.o.Dir, strings.TrimPrefix(object, digestfmt.Prefix)+".json"), nil
}

// Lookup answers the entry of object. A missing entry, and one that does not
// parse, names another object or carries a representation out of bounds, is
// answered as none and logged when present: the next pack records it again.
// Lookup takes no lock: each entry is replaced whole, so a read finds the
// old entry or the new one, also while a writer waits for a held file.
func (c *Catalogue) Lookup(object string) (CatalogueEntry, bool) {
	return c.lookup(object)
}

func (c *Catalogue) lookup(object string) (CatalogueEntry, bool) {
	p, err := c.path(object)
	if err != nil {
		return CatalogueEntry{}, false
	}
	// The entry opens with delete sharing, so a writer's replace never
	// waits for this read; the read keeps the entry it opened.
	f, err := recordfile.Open(p)
	if err != nil {
		return CatalogueEntry{}, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxCatalogueBytes+1))
	if err != nil || len(data) > maxCatalogueBytes {
		c.o.Logf("modelpack: the catalogue entry of %s is unreadable or too large; it reads as none", object)
		return CatalogueEntry{}, false
	}
	var cf catalogueFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cf); err != nil || cf.Version != 1 || cf.Object != object {
		c.o.Logf("modelpack: the catalogue entry of %s does not parse (%v); it reads as none", object, err)
		return CatalogueEntry{}, false
	}
	if err := cf.CatalogueEntry.check(); err != nil {
		c.o.Logf("modelpack: the catalogue entry of %s reads as none: %v", object, err)
		return CatalogueEntry{}, false
	}
	return cf.CatalogueEntry, true
}

// check refuses an entry out of bounds: a plain representation must carry
// the object's own digest and length, an archive another digest, an entry
// name and only the known encodings.
func (e CatalogueEntry) check() error {
	if !digestfmt.Valid(e.Object) || e.Length <= 0 || len(e.Representations) == 0 || len(e.Representations) > maxRepresentations {
		return errors.New("the entry's object, length or representation count is out of bounds")
	}
	for _, r := range e.Representations {
		if !digestfmt.Valid(r.Digest) || r.Size <= 0 || !filepath.IsAbs(r.Path) || strings.IndexByte(r.Path, 0) >= 0 || r.Identity == "" {
			return fmt.Errorf("a %s representation is out of bounds", r.Kind)
		}
		switch r.Kind {
		case KindPlain:
			if r.Digest != e.Object || r.Size != e.Length || r.Entry != "" || len(r.Encodings) != 0 || r.FillProven {
				return errors.New("a plain representation is not the object itself")
			}
		case KindArchive:
			if r.Digest == e.Object || r.Entry == "" || checkArchivePath(r.Entry) != nil {
				return errors.New("an archive representation names no entry of its own")
			}
			for _, enc := range r.Encodings {
				if Encoding(enc) == EncodingStored || decoderFor(Encoding(enc)) == nil {
					return fmt.Errorf("an archive representation names the encoding %q", enc)
				}
			}
		default:
			return fmt.Errorf("a representation of kind %q", r.Kind)
		}
	}
	return nil
}

// put writes e, replacing the entry of the same object.
func (c *Catalogue) put(e CatalogueEntry) error {
	if err := e.check(); err != nil {
		return fmt.Errorf("modelpack: catalogue entry of %s: %w", e.Object, err)
	}
	p, err := c.path(e.Object)
	if err != nil {
		return err
	}
	data, err := json.Marshal(catalogueFile{Version: 1, CatalogueEntry: e})
	if err != nil {
		return err
	}
	if len(data) > maxCatalogueBytes {
		return fmt.Errorf("modelpack: catalogue entry of %s is too large", e.Object)
	}
	tmp, err := os.CreateTemp(c.o.Dir, catalogueTemp+"*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	err = errors.Join(err, tmp.Sync(), tmp.Close())
	if err == nil {
		// Every write holds the folder lock, and an engine start waits
		// behind it: a file another program holds ends the write after a
		// few tries.
		err = recordfile.ReplaceTries(c.o.Context, catalogueWriteTries, tmp.Name(), p)
		if err != nil {
			c.o.Logf("modelpack: the catalogue entry of %s was not written; it is written at the next change: %v", e.Object, err)
		}
	}
	if err != nil {
		//unchecked: removing a partly written entry of this call; the write error is what the caller is told
		os.Remove(tmp.Name())
		return fmt.Errorf("modelpack: writing the catalogue entry of %s: %w", e.Object, err)
	}
	return nil
}

// record adds reps to the entry of object, replacing a representation of
// the same kind and path. pathReaders is sticky: once an app reads one copy
// of the object by path, the entry says so for good, and no later record of
// another copy clears it. An archive representation keeps its proven fill
// when its bytes digest is unchanged.
func (c *Catalogue) record(object string, length int64, pathReaders bool, reps ...Representation) error {
	unlock, err := c.lock()
	if err != nil {
		return err
	}
	defer unlock()
	e, ok := c.lookup(object)
	if ok && e.Length != length {
		return fmt.Errorf("modelpack: the catalogue entry of %s holds %d bytes, the record %d", object, e.Length, length)
	}
	if !ok {
		e = CatalogueEntry{Object: object, Length: length}
		if p, err := c.path(object); err == nil {
			if _, err := os.Lstat(p); err == nil {
				// An entry that stands and does not read may have said an
				// app reads the model by path: that stays said.
				c.o.Logf("modelpack: the catalogue entry of %s is rebuilt and counts as read by path", object)
				e.PathReaders = true
			}
		}
	}
	e.PathReaders = e.PathReaders || pathReaders
	for _, r := range reps {
		i := slices.IndexFunc(e.Representations, func(old Representation) bool {
			return old.Kind == r.Kind && samePath(old.Path, r.Path)
		})
		if i < 0 {
			e.Representations = append(e.Representations, r)
			continue
		}
		if e.Representations[i].Digest == r.Digest && e.Representations[i].Identity == r.Identity {
			r.FillProven = r.FillProven || e.Representations[i].FillProven
			r.Damaged = r.Damaged || e.Representations[i].Damaged
		}
		e.Representations[i] = r
	}
	for len(e.Representations) > maxRepresentations {
		i := slices.IndexFunc(e.Representations, func(r Representation) bool { return r.Kind == KindPlain })
		if i < 0 {
			i = 0
		}
		e.Representations = slices.Delete(e.Representations, i, i+1)
	}
	return c.put(e)
}

// RecordPathRead records the proven file at path, of digest object and
// size, as a plain representation an app reads by its path. Nothing hashes
// or holds the file beyond reading its identity, and the entry reads path
// readers from then on: no package is built for the object, and no plain
// file of it is removed.
func (c *Catalogue) RecordPathRead(path, object string, size int64) error {
	if !filepath.IsAbs(path) || !digestfmt.Valid(object) || size <= 0 {
		return fmt.Errorf("modelpack: a path-read file of %q at %q is out of bounds", object, path)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != size {
		return fmt.Errorf("%w: %s is no regular file of %d bytes (%v)", ErrCorrupt, path, size, err)
	}
	identity, err := fileIdentity(f)
	if err != nil {
		return err
	}
	return c.record(object, size, true, Representation{Kind: KindPlain, Digest: object, Size: size, Path: filepath.Clean(path), Identity: identity})
}

// RecordPlain records the proven file at path, of digest object and size,
// as a plain representation OA itself owns: a loader may fill from it at
// once, and the settle pass removes it once a package's fill is proven and
// no app reads it by path.
func (c *Catalogue) RecordPlain(path, object string, size int64) error {
	if !filepath.IsAbs(path) || !digestfmt.Valid(object) || size <= 0 {
		return fmt.Errorf("modelpack: a plain file of %q at %q is out of bounds", object, path)
	}
	identity, err := identityOf(path)
	if err != nil {
		return err
	}
	if !sameIdentity(path, identity, size) {
		return fmt.Errorf("%w: %s is no regular file of %d bytes", ErrCorrupt, path, size)
	}
	return c.record(object, size, false, Representation{Kind: KindPlain, Digest: object, Size: size, Path: filepath.Clean(path), Identity: identity})
}

// Choose is the representation a loader fills object from. byPath asks for
// a file an engine reads by its path: the plain file. Otherwise an archive
// admitted for object comes first, since its fill is the faster one; then
// the plain file. A representation whose file is gone or holds another
// identity than the one recorded is passed over. FillAdmitted checks the
// archive again against its admission on every load.
func (c *Catalogue) Choose(adm *Admissions, object string, byPath bool) (Representation, bool) {
	e, ok := c.Lookup(object)
	if !ok {
		return Representation{}, false
	}
	order := []string{KindArchive, KindPlain}
	if byPath {
		order = []string{KindPlain}
	}
	for _, kind := range order {
		for _, r := range e.Representations {
			if r.Kind == kind && choosable(adm, object, r) {
				return r, true
			}
		}
	}
	return Representation{}, false
}

// choosable reports that a loader may fill object from r: r is not marked
// damaged, its file holds the identity recorded, and an archive has an
// admission of object at its path.
func choosable(adm *Admissions, object string, r Representation) bool {
	if r.Damaged || !sameIdentity(r.Path, r.Identity, r.Size) {
		return false
	}
	if r.Kind == KindArchive {
		a, ok := adm.Lookup(r.Digest, object)
		return ok && samePath(a.Path, r.Path)
	}
	return true
}

// ProvenSection is a section filled from an admitted archive: it reports
// whether its proof hashed every span against the object (Proven) and the
// object's digest. modelfiles.Section on Windows is one.
type ProvenSection interface {
	Proven() bool
	Digest() string
}

// FillProven records that a fill of the archive of bytes digest archive,
// whose section s a loader filled with FillAdmitted, was proven bit-exact
// against the object's digest by Section.Prove (rulings 2026-11-22 §2,
// "Which copy is kept"). It then settles the entry: when the policy's
// ReplacePlain holds and no app reads the model by path, each plain file
// that still holds the identity recorded for it is removed and its
// representation leaves the entry. A plain file that cannot be removed, or
// holds another identity, stays and is logged. It reports the plain files
// removed.
func (c *Catalogue) FillProven(archive string, s ProvenSection) ([]string, error) {
	if s == nil || !s.Proven() {
		return nil, errors.New("modelpack: the section's fill is not proven")
	}
	object := s.Digest()
	unlock, err := c.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	e, ok := c.lookup(object)
	if !ok {
		return nil, fmt.Errorf("modelpack: no catalogue entry of %s", object)
	}
	i := slices.IndexFunc(e.Representations, func(r Representation) bool { return r.Kind == KindArchive && r.Digest == archive })
	if i < 0 {
		return nil, fmt.Errorf("modelpack: %s is no archive representation of %s", archive, object)
	}
	if e.Representations[i].Damaged {
		return nil, fmt.Errorf("modelpack: package %s of %s is marked damaged", archive, object)
	}
	e.Representations[i].FillProven = true
	if err := c.put(e); err != nil {
		return nil, err
	}
	if c.o.KeepPlain {
		c.o.Logf("modelpack: %s: the fill of package %s is proven; the runtime settles its plain file", object, archive)
		return nil, nil
	}
	removed, _, err := c.settle(e, false)
	return removed, err
}

// MarkDamaged records that a proof of a fill from the package of bytes
// digest archive found other bytes than object's (amended A4). The
// representation loses its proven fill, and Choose and the settle pass pass
// it over until a pack records the package again under another identity:
// the plain file stays the one OA loads. A loader marks it as it finds the
// damage, in whichever process.
func (c *Catalogue) MarkDamaged(archive, object string) error {
	unlock, err := c.lock()
	if err != nil {
		return err
	}
	defer unlock()
	e, ok := c.lookup(object)
	if !ok {
		return fmt.Errorf("modelpack: no catalogue entry of %s", object)
	}
	i := slices.IndexFunc(e.Representations, func(r Representation) bool { return r.Kind == KindArchive && r.Digest == archive })
	if i < 0 {
		return fmt.Errorf("modelpack: %s is no archive representation of %s", archive, object)
	}
	e.Representations[i].Damaged, e.Representations[i].FillProven = true, false
	return c.put(e)
}

// MarkPlainDamaged records that a proof of a load from the plain file at
// path found other bytes than object's. The representation is passed over
// from then on, and the runtime, which settles the catalogue, tells the
// person and fetches the model again; the file itself stays. A file the
// catalogue holds no representation of is first recorded as read by path
// (RecordPathRead), since no download of OA's recorded it. A file marked
// already is not written again, so the mark is told once.
func (c *Catalogue) MarkPlainDamaged(path, object string, size int64) error {
	at := func(e CatalogueEntry) int {
		return slices.IndexFunc(e.Representations, func(r Representation) bool { return r.Kind == KindPlain && samePath(r.Path, path) })
	}
	e, ok := c.Lookup(object)
	if !ok || at(e) < 0 {
		if err := c.RecordPathRead(path, object, size); err != nil {
			return err
		}
	}
	unlock, err := c.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if e, ok = c.lookup(object); !ok {
		return fmt.Errorf("modelpack: no catalogue entry of %s", object)
	}
	i := at(e)
	if i < 0 {
		return fmt.Errorf("modelpack: %s is no plain representation of %s", path, object)
	}
	if e.Representations[i].Damaged {
		return nil
	}
	e.Representations[i].Damaged = true
	return c.put(e)
}

// moveAside gives the file at path the first free name of
// <path>.damaged, <path>.damaged-2 and on, and answers it; no file is
// overwritten.
func moveAside(path string) (string, error) {
	var err error
	for i := 1; i <= maxAsideNames; i++ {
		aside := path + ".damaged"
		if i > 1 {
			aside += "-" + strconv.Itoa(i)
		}
		if _, serr := os.Lstat(aside); serr == nil {
			continue
		}
		if err = renameAside(path, aside); err == nil {
			return aside, nil
		}
		if _, serr := os.Lstat(aside); serr != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("modelpack: %s.damaged to %s.damaged-%d are taken: %w", path, path, maxAsideNames, os.ErrExist)
}

// maxAsideNames is how many names beside a damaged file are tried.
const maxAsideNames = 100

// sameFileOf reports that two identities name one file, whatever its write
// time: the same volume and file index, or device and inode.
func sameFileOf(a, b string) bool {
	i, j := strings.LastIndexByte(a, ':'), strings.LastIndexByte(b, ':')
	return i > 0 && j > 0 && a[:i] == b[:j]
}

// damagedFileAt reports that path holds the damaged file recorded as
// identity and size, and whether a program wrote into it since: its write
// time is another than recorded.
func damagedFileAt(path, identity string, size int64) (same, written bool) {
	if sameIdentity(path, identity, size) {
		return true, false
	}
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() != size {
		return false, false
	}
	now, err := identityOf(path)
	if err != nil || !sameFileOf(now, identity) {
		return false, false
	}
	return true, true
}

// PlainDamaged reports that the plain file of object at path is marked
// damaged (MarkPlainDamaged): a loader fills nothing from it until the
// runtime replaces it.
func (c *Catalogue) PlainDamaged(object, path string) bool {
	e, ok := c.Lookup(object)
	return ok && slices.ContainsFunc(e.Representations, func(r Representation) bool {
		return r.Kind == KindPlain && r.Damaged && samePath(r.Path, path)
	})
}

// lock serialises a read, change and write of an entry with every other
// writer of the folder: this process's through c.mu, and other processes'
// (the runtime's packer, a provider host's proven fill) through a lock on
// the folder's .lock file, so no writer puts back an entry another changed
// meanwhile (a sticky path reader above all).
func (c *Catalogue) lock() (func(), error) {
	c.mu.Lock()
	unlock, err := lockFolder(filepath.Join(c.o.Dir, catalogueLock))
	if err != nil {
		c.mu.Unlock()
		return nil, fmt.Errorf("modelpack: the catalogue's lock: %w", err)
	}
	return func() {
		unlock()
		c.mu.Unlock()
	}, nil
}

// catalogueWriteTries bounds a catalogue write that meets a file another
// program holds: about a second in all.
var catalogueWriteTries = recordfile.Tries{Max: 8, Spin: 1, Pause: 125 * time.Millisecond}

// catalogueLock is the file whose lock serialises the folder's writers.
const catalogueLock = ".lock"

// Settle settles every entry whose archive's fill a loader proved
// (FillProven), as FillProven settles one, and reports the plain files
// removed. The runtime runs it, since its catalogue knows the path readers
// (INF-MP16); a catalogue opened with KeepPlain removes nothing. An entry
// that cannot be read is passed over, as Lookup reads it.
func (c *Catalogue) Settle() ([]string, error) {
	removed, _, err := c.SettleObserved()
	return removed, err
}

// SettlementObservation tells the runtime which existing inputs can still
// change a plain-file decision made by this pass.
type SettlementObservation struct {
	Readers bool // a current reader held a still-eligible plain file
	Retry   bool // a file or admission could change without a catalogue commit
}

// MaySettle reports whether this catalogue can remove a plain representation.
func (c *Catalogue) MaySettle() bool {
	return !c.o.KeepPlain && c.policy.ReplacePlain
}

// SettleObserved performs Settle and reports the pending inputs from that pass.
func (c *Catalogue) SettleObserved() ([]string, SettlementObservation, error) {
	var pending SettlementObservation
	if !c.MaySettle() {
		// FillProven logs why a plain file stays when it marks the fill.
		return nil, pending, nil
	}
	names, err := filepath.Glob(filepath.Join(c.o.Dir, "*.json"))
	if err != nil {
		return nil, pending, err
	}
	var removed []string
	var failures []error
	for _, name := range names {
		object := digestfmt.Prefix + strings.TrimSuffix(filepath.Base(name), ".json")
		if !digestfmt.Valid(object) {
			continue
		}
		unlock, err := c.lock()
		if err != nil {
			return removed, pending, err
		}
		if e, ok := c.lookup(object); ok {
			gone, observation, err := c.settle(e, true)
			pending.Readers = pending.Readers || observation.Readers
			pending.Retry = pending.Retry || observation.Retry
			removed = append(removed, gone...)
			if err != nil {
				failures = append(failures, err)
			}
		}
		unlock()
	}
	return removed, pending, errors.Join(failures...)
}

// settle removes the plain files of e once a proven archive replaces them.
// It runs under c.lock. A pass (quiet) logs removals and failures alone;
// FillProven also logs why a plain file stays.
func (c *Catalogue) settle(e CatalogueEntry, quiet bool) ([]string, SettlementObservation, error) {
	var pending SettlementObservation
	if !e.Has(KindPlain) {
		return nil, pending, nil
	}
	at := slices.IndexFunc(e.Representations, func(r Representation) bool {
		if r.Kind != KindArchive || !r.FillProven || r.Damaged {
			return false
		}
		if c.o.Admissions != nil {
			return choosable(c.o.Admissions, e.Object, r)
		}
		return !r.Damaged && sameIdentity(r.Path, r.Identity, r.Size)
	})
	proven := at >= 0
	if !proven {
		pending.Retry = c.policy.ReplacePlain && !e.PathReaders && slices.ContainsFunc(e.Representations, func(r Representation) bool {
			return r.Kind == KindArchive && r.FillProven && !r.Damaged
		})
		return nil, pending, nil
	}
	keeps := func(format string, args ...any) {
		if !quiet {
			c.o.Logf(format, args...)
		}
	}
	if !c.policy.ReplacePlain {
		keeps("modelpack: %s keeps its plain file: not every loader of OA's chooses a representation yet", e.Object)
		return nil, pending, nil
	}
	if e.PathReaders {
		keeps("modelpack: %s keeps its plain file: a path-reading app uses the model", e.Object)
		return nil, pending, nil
	}
	var removed []string
	kept := e.Representations[:0:0]
	for _, r := range e.Representations {
		if r.Kind != KindPlain {
			kept = append(kept, r)
		}
	}
	// A plain file is all its names: the job store's, and each name
	// LinkResult gave it that the runtime recorded (RecordName). Its bytes
	// leave only with every name, so one name a path reader reads keeps
	// them all.
	for _, names := range plainFiles(e.Representations) {
		live := names[:0:0]
		for _, r := range names {
			if sameIdentity(r.Path, r.Identity, r.Size) {
				live = append(live, r)
				continue
			}
			if _, err := os.Lstat(r.Path); errors.Is(err, os.ErrNotExist) {
				c.o.Logf("modelpack: %s: its plain file %s is gone; the entry no longer names it", e.Object, r.Path)
				continue
			}
			// A name that holds another file now, or cannot be read, stays
			// recorded and is never removed by this record.
			keeps("modelpack: %s keeps the name %s: it holds another file than the one recorded", e.Object, r.Path)
			kept = append(kept, r)
			pending.Retry = true
		}
		if i := slices.IndexFunc(live, func(r Representation) bool { return c.o.PathReaders == nil || c.o.PathReaders(r.Path) }); i >= 0 {
			pending.Readers = true
			for _, r := range live {
				keeps("modelpack: %s keeps its plain file %s: a path-reading app reads it at %s", e.Object, r.Path, live[i].Path)
			}
			kept = append(kept, live...)
			continue
		}
		// Each name is removed only while the file holds exactly the names
		// still to remove: a name nobody recorded keeps the file.
		c.dropLinkchecks(live)
		left := len(live)
		for _, r := range live {
			if err := fileid.LocalPath(r.Path); err != nil {
				keeps("modelpack: %s keeps its plain file %s: %v", e.Object, r.Path, err)
				kept = append(kept, r)
				continue
			}
			if err := removePlain(r, left); err != nil {
				c.o.Logf("modelpack: %s keeps its plain file %s: %v", e.Object, r.Path, err)
				if !errors.Is(err, os.ErrNotExist) {
					kept = append(kept, r)
					pending.Retry = true
				}
				continue
			}
			left--
			c.o.Logf("modelpack: %s: the plain file %s (%d bytes) was removed; package %s at %s, whose fill was proven bit-exact against the object, replaces it",
				e.Object, r.Path, r.Size, e.Representations[at].Digest, e.Representations[at].Path)
			removed = append(removed, r.Path)
		}
	}
	if len(kept) == len(e.Representations) {
		return nil, pending, nil
	}
	e.Representations = kept
	return removed, pending, c.put(e)
}

// plainFiles groups the plain representations of reps by file: the names
// of one file share its volume and file index and its size; a name
// recorded after a write carries a later write time.
func plainFiles(reps []Representation) [][]Representation {
	var files [][]Representation
	for _, r := range reps {
		if r.Kind != KindPlain {
			continue
		}
		i := slices.IndexFunc(files, func(f []Representation) bool { return sameFileOf(f[0].Identity, r.Identity) && f[0].Size == r.Size })
		if i < 0 {
			files = append(files, []Representation{r})
			continue
		}
		files[i] = append(files[i], r)
	}
	return files
}

// sameIdentity reports that path holds a regular file of size with the
// identity recorded.
func sameIdentity(path, identity string, size int64) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != size {
		return false
	}
	got, err := fileIdentity(f)
	return err == nil && got == identity
}

// identityOf is the identity of the regular file at path.
func identityOf(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return "", fmt.Errorf("%w: %s: not a regular file (%v)", ErrCorrupt, path, err)
	}
	return fileIdentity(f)
}

// encodingsOf lists the encodings an archive file's units use beside
// stored, in a stable order.
func encodingsOf(a ArchiveFile) []string {
	var out []string
	for _, c := range a.Index.Chunks {
		if c.Encoding != EncodingStored && !slices.Contains(out, string(c.Encoding)) {
			out = append(out, string(c.Encoding))
		}
	}
	slices.Sort(out)
	return out
}

// RecordAdmitted records the package Admit admitted under archive as an
// archive representation of object: a package from the NAS, a peer or a
// mirror (INF-MP13). The package file must still be the admitted one, as
// FillAdmitted checks it. The entry's path readers stay as they are.
func (c *Catalogue) RecordAdmitted(adm *Admissions, records *modelfiles.SpanRecords, archive, object string) error {
	a, ok := adm.Lookup(archive, object)
	if !ok {
		return fmt.Errorf("%w: %s as %s", ErrNotAdmitted, archive, object)
	}
	file, err := admittedFile(adm, records, archive, object)
	if err != nil {
		return err
	}
	return c.record(object, file.Index.Length, false, Representation{Kind: KindArchive, Digest: a.Archive, Size: a.Size,
		Path: a.Path, Identity: a.Identity, Entry: a.Entry, Encodings: encodingsOf(file)})
}

// Packaged lists the objects whose admitted package a loader that receives
// bytes fills from now, and whose fill a loader proved: Choose answers an
// archive for each, and one archive Choose would answer is fill-proven, as
// the settle pass counts one before it removes a plain file. A package no
// loader filled, such as one of a model an engine reads by path, lists
// nothing. They are what OA's model store holds as packages, which the
// runtime tells its router beside the storage inventory (INF-MP16,
// "Listing").
func (c *Catalogue) Packaged(adm *Admissions) ([]string, error) {
	names, err := filepath.Glob(filepath.Join(c.o.Dir, "*.json"))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, name := range names {
		object := digestfmt.Prefix + strings.TrimSuffix(filepath.Base(name), ".json")
		if !digestfmt.Valid(object) {
			continue
		}
		// The proven archive need not be the one Choose answers first: a
		// package packed again in place of a damaged one is recorded at its
		// earlier place, unproven, while the settle pass removes the plain
		// file by the other archive's proof.
		e, ok := c.Lookup(object)
		if !ok {
			continue
		}
		if r, ok := c.Choose(adm, object, false); !ok || r.Kind != KindArchive {
			continue
		}
		if slices.ContainsFunc(e.Representations, func(r Representation) bool {
			return r.Kind == KindArchive && r.FillProven && choosable(adm, object, r)
		}) {
			out = append(out, object)
		}
	}
	return out, nil
}

// Held lists the objects OA's own model store holds for a loader now: each
// entry no app reads by path whose admitted package is fill-proven
// (Packaged), or whose plain file Choose answers.
func (c *Catalogue) Held(adm *Admissions) ([]string, error) {
	packaged, err := c.Packaged(adm)
	entries, eerr := c.Entries()
	if eerr != nil {
		return packaged, errors.Join(err, eerr)
	}
	out := packaged
	for _, e := range entries {
		if e.PathReaders || slices.Contains(out, e.Object) {
			continue
		}
		if r, ok := c.Choose(adm, e.Object, true); ok && r.Kind == KindPlain {
			out = append(out, e.Object)
		}
	}
	return out, err
}

// RetireDamaged replaces the damaged plain files of object once a plain
// file of the object proven on this computer, and no name of a damaged
// one, stands beside them: the object's span record in records is bound
// to that file (provenHere). Without such a record nothing changes. Each name after a damaged file's first,
// such as a part's name in a model's folder, comes to lead to the proven
// copy in one step (replaceName): the name always leads to a file. Only
// when every such name was replaced does the first name, the download's
// own result, go, and the damaged bytes with it. A name that cannot be
// replaced keeps the damaged file and its mark; the loaders choose the
// proven copy, and the next call tries again. A file an app reads by path
// is never touched, and a damaged file with names the catalogue does not
// record keeps them (removePlain counts the file's links). It answers the
// damaged names that now lead elsewhere or are gone.
func (c *Catalogue) RetireDamaged(object string, records *modelfiles.SpanRecords) ([]string, error) {
	unlock, err := c.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	e, ok := c.lookup(object)
	if !ok || e.PathReaders {
		return nil, nil
	}
	at := slices.IndexFunc(e.Representations, func(r Representation) bool {
		return r.Kind == KindPlain && !r.Damaged && sameIdentity(r.Path, r.Identity, r.Size) &&
			!slices.ContainsFunc(e.Representations, func(d Representation) bool { return d.Damaged && d.Identity == r.Identity }) &&
			provenHere(records, object, r.Path)
	})
	if at < 0 {
		return nil, nil
	}
	fresh := e.Representations[at]
	// The proven copy is held with writes refused while names are linked
	// to it. A link changes its binding; the binding it has afterwards is
	// recorded as proven too, since no write reached it meanwhile.
	guard, proof := guardProven(records, object, fresh.Path)
	if guard == nil {
		c.o.Logf("modelpack: %s keeps its damaged files: the proven copy %s cannot be held against writes now; the next pass tries again", object, fresh.Path)
		return nil, nil
	}
	defer guard.Close()
	defer func() { rebindProven(c.o.Context, records, object, guard, proof, c.o.Logf) }()
	var damaged []Representation
	kept := e.Representations[:0:0]
	for _, r := range e.Representations {
		if r.Kind == KindPlain && r.Damaged {
			damaged = append(damaged, r)
			continue
		}
		kept = append(kept, r)
	}
	if len(damaged) == 0 {
		return nil, nil
	}
	var removed []string
	var noRoom error
	for _, names := range plainFiles(damaged) {
		left := len(names)
		whole := true
		// With the first name gone, the bytes a program wrote into the file
		// stay under a later name moved aside before the names are replaced.
		_, gone := os.Lstat(names[0].Path)
		keepWritten := errors.Is(gone, os.ErrNotExist)
		for _, r := range names[1:] {
			same, written := damagedFileAt(r.Path, r.Identity, r.Size)
			if keepWritten && same && written {
				aside, err := moveAside(r.Path)
				if err != nil {
					c.logKept(r.Path, err, "modelpack: %s keeps its damaged file under %s, which a program wrote into: %v", object, r.Path, err)
					kept = append(kept, r)
					whole = false
					continue
				}
				c.o.Logf("modelpack: %s: the damaged plain file under %s, which a program wrote into, was kept as %s", object, r.Path, aside)
				keepWritten, same = false, true
				if err := retireStep(); err != nil {
					return removed, err
				}
			}
			if !same {
				// A pass that stopped after this name was replaced left it
				// leading to the proven copy, or to a proven copy of its
				// bytes: the name counts as replaced.
				if st, err := os.Lstat(r.Path); err == nil && replacedName(r.Path, st, fresh) {
					if identity, err := identityOf(r.Path); err == nil {
						c.o.Logf("modelpack: %s: the name %s leads to the proven copy already", object, r.Path)
						kept = append(kept, Representation{Kind: KindPlain, Digest: object, Size: fresh.Size, Path: r.Path, Identity: identity})
						removed = append(removed, r.Path)
						left--
						continue
					}
				}
			}
			if _, err := os.Lstat(r.Path); errors.Is(err, os.ErrNotExist) && same {
				// Moved aside: the name leads to the proven copy from now.
			} else if _, aside := os.Lstat(r.Path + ".damaged"); errors.Is(err, os.ErrNotExist) && aside == nil {
				// A pass that stopped after moving the written file aside
				// left the name empty: it leads to the proven copy now.
				c.o.Logf("modelpack: %s: the name %s, moved aside by an earlier pass, leads to the proven copy", object, r.Path)
				// The written bytes stand aside already: no later name is
				// moved aside for them.
				keepWritten = false
			} else if errors.Is(err, os.ErrNotExist) {
				c.o.Logf("modelpack: %s: its damaged plain file's name %s is gone", object, r.Path)
				left--
				continue
			} else if !same {
				c.o.Logf("modelpack: %s keeps the name %s: it holds another file than the damaged one recorded", object, r.Path)
				kept = append(kept, r)
				whole = false
				continue
			}
			if err := localPath(r.Path); err != nil {
				c.o.Logf("modelpack: %s keeps its damaged file under %s: %v", object, r.Path, err)
				kept = append(kept, r)
				whole = false
				continue
			}
			if identity, err := replaceName(fresh, r.Path); err != nil {
				if errors.Is(err, ErrNoRoomForName) {
					noRoom = errors.Join(noRoom, err)
				}
				c.logKept(r.Path, err, "modelpack: %s keeps its damaged file under %s; the proven copy %s is used meanwhile: %v", object, r.Path, fresh.Path, err)
				kept = append(kept, r)
				whole = false
				continue
			} else {
				c.o.Logf("modelpack: %s: the name %s leads to the proven copy %s", object, r.Path, fresh.Path)
				kept = append(kept, Representation{Kind: KindPlain, Digest: object, Size: fresh.Size, Path: r.Path, Identity: identity})
				removed = append(removed, r.Path)
				if err := retireStep(); err != nil {
					return removed, err
				}
			}
			left--
		}
		first := names[0]
		same, written := damagedFileAt(first.Path, first.Identity, first.Size)
		switch {
		case !whole:
			kept = append(kept, first)
			continue
		case same && written:
			// A program wrote into the file: its bytes stay, under a name
			// beside the old one.
			aside, err := moveAside(first.Path)
			if err != nil {
				c.logKept(first.Path, err, "modelpack: %s keeps its damaged plain file %s, which a program wrote into: %v", object, first.Path, err)
				kept = append(kept, first)
				continue
			}
			c.o.Logf("modelpack: %s: the damaged plain file %s, which a program wrote into, was kept as %s; a proven copy replaces it", object, first.Path, aside)
			removed = append(removed, first.Path)
			if err := retireStep(); err != nil {
				return removed, err
			}
			continue
		case !same:
			if _, err := os.Lstat(first.Path); errors.Is(err, os.ErrNotExist) {
				c.o.Logf("modelpack: %s: its damaged plain file %s is gone; the entry no longer names it", object, first.Path)
				continue
			}
			c.o.Logf("modelpack: %s keeps the name %s: it holds another file than the damaged one recorded", object, first.Path)
			kept = append(kept, first)
			continue
		}
		if err := localPath(first.Path); err != nil {
			c.o.Logf("modelpack: %s keeps its damaged plain file %s: %v", object, first.Path, err)
			kept = append(kept, first)
			continue
		}
		if err := removePlain(first, left); err != nil && !errors.Is(err, os.ErrNotExist) {
			c.logKept(first.Path, err, "modelpack: %s keeps its damaged plain file %s: %v", object, first.Path, err)
			kept = append(kept, first)
			continue
		}
		c.o.Logf("modelpack: %s: the damaged plain file %s (%d bytes) was removed; a proven copy replaces it", object, first.Path, first.Size)
		removed = append(removed, first.Path)
		if err := retireStep(); err != nil {
			return removed, err
		}
	}
	if len(removed) == 0 && len(kept) == len(e.Representations) {
		return nil, noRoom
	}
	e.Representations = kept
	return removed, errors.Join(noRoom, c.put(e))
}

// ErrNoRoomForName is a damaged file's name that leads to it still: no
// link to the proven copy could be made, and its volume has no room for a
// copy.
var ErrNoRoomForName = errors.New("modelpack: no room on the volume for a copy of the proven file under the damaged file's name")

// provenHere reports that the object's span record holds the binding of
// the file at path: a fill on this computer hashed that file's bytes to
// the object's digest.
func provenHere(records *modelfiles.SpanRecords, object, path string) bool {
	if records == nil {
		return false
	}
	rec, ok := records.Lookup(object)
	if !ok {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	binding, err := modelfiles.FileBinding(f.Fd())
	return err == nil && rec.Holds(binding)
}

// guardProven opens the proven file at path with writes refused
// (openGuard) and answers it with its binding, the one its span record
// holds. nil when it cannot be held so or is not proven through the held
// handle.
func guardProven(records *modelfiles.SpanRecords, object, path string) (*os.File, string) {
	rec, ok := records.Lookup(object)
	if !ok {
		return nil, ""
	}
	f, err := openGuard(path)
	if err != nil {
		return nil, ""
	}
	binding, err := modelfiles.FileBinding(f.Fd())
	if err != nil || !rec.Holds(binding) {
		f.Close()
		return nil, ""
	}
	return f, binding
}

// rebindProven records the binding guard has now as proven beside proof,
// the binding it was proven under. Only names were added while guard
// refused writes; a binding that names another file or size is not
// recorded.
func rebindProven(ctx context.Context, records *modelfiles.SpanRecords, object string, guard *os.File, proof string, logf func(string, ...any)) {
	now, err := modelfiles.FileBinding(guard.Fd())
	if err != nil || now == proof || !sameContentBinding(proof, now) {
		return
	}
	rec, ok := records.Lookup(object)
	if !ok || !rec.Holds(proof) || rec.Holds(now) {
		return
	}
	rec.Bindings = append(rec.Bindings, now)
	if err := records.Put(ctx, rec); err != nil {
		logf("modelpack: %s: the proven copy's binding after its new names was not recorded: %v", object, err)
	}
}

// linkName makes a new name of a file; a test replaces it.
var linkName = os.Link

// retireStep runs after each change RetireDamaged makes on disk, before
// the catalogue entry is saved; a test stops there, as a crash does.
var retireStep = func() error { return nil }

// replaceStep runs between the two steps of replaceName; a test stops
// there.
var replaceStep = func() error { return nil }

// replaceName makes name lead to the proven file fresh: a link to it
// beside name, or where no link can be made (another volume, a file system
// without links) a copy streamed beside name and proven against fresh's
// digest while it is written; then that file renamed over name in one step
// (renameOver), so name leads to the old file or to the new one at every
// moment. The read-only mark of the file name led to stays on its other
// names. A file left beside name by an earlier attempt is replaced. A
// volume without room for the copy is ErrNoRoomForName. It answers the
// identity of the file name now leads to.
func replaceName(fresh Representation, name string) (string, error) {
	beside := name + ".oa-replacing"
	if st, err := os.Lstat(beside); err == nil {
		// Only a file this call would have made goes: another name of the
		// proven copy, or a copy of its bytes. Any other file there stays.
		if !sameBytes(beside, st, fresh) {
			return "", fmt.Errorf("%s holds another file; the damaged name stays", beside)
		}
		if err := layout.Unlink(beside); err != nil {
			return "", fmt.Errorf("the file left at %s stays: %w", beside, err)
		}
	}
	identity := fresh.Identity
	if err := linkName(fresh.Path, beside); err != nil {
		if cerr := copyBeside(fresh, beside); cerr != nil {
			return "", fmt.Errorf("no link to the proven copy beside the name (%v), and no copy: %w", err, cerr)
		}
		// The copy is a file of its own; a rename keeps its identity.
		if identity, err = identityOf(beside); err != nil {
			//unchecked: the copy goes; the name keeps its file
			layout.Unlink(beside)
			return "", err
		}
	}
	if err := replaceStep(); err != nil {
		return "", err
	}
	// A name found empty takes the file only while it stays empty.
	rename := renameOver
	if _, err := os.Lstat(name); errors.Is(err, os.ErrNotExist) {
		rename = renameAside
	}
	if err := rename(beside, name); err != nil {
		//unchecked: the file beside the name goes; the name keeps its file
		layout.Unlink(beside)
		return "", err
	}
	return identity, nil
}

// sameBytes reports that the file at path, which st describes, is fresh,
// or a regular file holding fresh's bytes.
func sameBytes(path string, st os.FileInfo, fresh Representation) bool {
	if !st.Mode().IsRegular() || st.Size() != fresh.Size {
		return false
	}
	if same, err := fileid.SameFile(path, fresh.Path); err == nil && same {
		return true
	}
	return hashedFile(path) == fresh.Digest
}

// replacedName reports that the name at path, which st describes, leads to
// the proven copy fresh, as replaceName leaves it: a link to fresh, or a
// copy of its bytes where no link can be made. Only a name on another
// volume than fresh's, or on a volume that makes no link to fresh, is
// hashed; a name beside fresh is a replaced one only as a link.
func replacedName(path string, st os.FileInfo, fresh Representation) bool {
	if !st.Mode().IsRegular() || st.Size() != fresh.Size {
		return false
	}
	if same, err := fileid.SameFile(path, fresh.Path); err == nil && same {
		return true
	}
	if id, err := identityOf(path); err == nil && volumeOf(id) == volumeOf(fresh.Identity) && linksBeside(fresh, path) {
		return false
	}
	return hashedFile(path) == fresh.Digest
}

// volumeOf answers the volume field of a file identity.
func volumeOf(identity string) string {
	volume, _, _ := strings.Cut(identity, ":")
	return volume
}

// linksBeside reports that a link to fresh can be made beside name: one is
// made under name's folder and removed again.
func linksBeside(fresh Representation, name string) bool {
	probe := name + linkcheckSuffix
	if _, err := os.Lstat(probe); err == nil && !dropLinkcheck(fresh.Path, probe, log.Printf) {
		return false
	}
	if err := linkName(fresh.Path, probe); err != nil {
		return false
	}
	//unchecked: the probe is a second name of the proven copy; a later call removes it
	layout.Unlink(probe)
	return true
}

// linkcheckSuffix ends the probe name linksBeside makes beside a name.
const linkcheckSuffix = ".oa-linkcheck"

// dropLinkcheck removes probe, a name linksBeside made, while it leads to
// the same file as good; the removal goes through a handle of good, so a
// file put under probe meanwhile stays. It reports that probe is gone. A
// probe that leads to another file stays and is reported.
func dropLinkcheck(good, probe string, logf func(string, ...any)) bool {
	st, err := os.Lstat(probe)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil || !st.Mode().IsRegular() {
		logf("modelpack: the probe name %s stays: it is no regular file (%v)", probe, err)
		return false
	}
	held, err := openGuard(good)
	if err != nil {
		logf("modelpack: the probe name %s stays: %s cannot be held: %v", probe, good, err)
		return false
	}
	defer held.Close()
	if err := layout.UnlinkSame(probe, held); err != nil {
		logf("modelpack: the probe name %s of %s could not be removed: %v", probe, good, err)
		return false
	}
	logf("modelpack: the probe name %s, a second name of %s left by a stopped pass, was removed", probe, good)
	return true
}

// dropLinkchecks removes the probe names linksBeside left beside the
// names in rs that still lead to their recorded file.
func (c *Catalogue) dropLinkchecks(rs []Representation) {
	for _, r := range rs {
		if _, err := os.Lstat(r.Path + linkcheckSuffix); err == nil {
			dropLinkcheck(r.Path, r.Path+linkcheckSuffix, c.o.Logf)
		}
	}
}

// hashedFile answers the digest of the file at path, "" when it cannot be
// read; a test replaces it to count the files hashed.
var hashedFile = func(path string) string {
	in, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer in.Close()
	h := sha256.New()
	if _, err := io.Copy(h, in); err != nil {
		return ""
	}
	return digestfmt.Prefix + hex.EncodeToString(h.Sum(nil))
}

// localPath refuses a name on a volume that does not report itself local;
// a test replaces it.
var localPath = fileid.LocalPath

// roomFor refuses a volume with less room than n bytes; a test replaces it.
var roomFor = freeSpace

// copyBeside streams the proven file fresh to the new file beside, on
// beside's volume, hashing the bytes as they are written; a copy whose
// digest is not fresh's is removed. A volume with less room than the file
// is ErrNoRoomForName.
func copyBeside(fresh Representation, beside string) (err error) {
	if err := roomFor(filepath.Dir(beside), fresh.Size); err != nil {
		return fmt.Errorf("%w: %v", ErrNoRoomForName, err)
	}
	in, err := os.Open(fresh.Path)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(beside, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			//unchecked: the copy this call made goes with its error
			os.Remove(beside)
		}
	}()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), in)
	if err != nil {
		return err
	}
	if n != fresh.Size || digestfmt.Prefix+hex.EncodeToString(h.Sum(nil)) != fresh.Digest {
		return fmt.Errorf("the copy of %s holds other bytes than its digest %s", fresh.Path, fresh.Digest)
	}
	return out.Sync()
}

// Damaged reports that a plain file of object is marked damaged.
func (c *Catalogue) Damaged(object string) bool {
	e, ok := c.Lookup(object)
	return ok && slices.ContainsFunc(e.Representations, func(r Representation) bool { return r.Kind == KindPlain && r.Damaged })
}

// bindingHead is the first n colon-separated fields of binding; "" when it
// has fewer.
func bindingHead(binding string, n int) string {
	fields := strings.SplitN(binding, ":", n+1)
	if len(fields) < n {
		return ""
	}
	return strings.Join(fields[:n], ":")
}
