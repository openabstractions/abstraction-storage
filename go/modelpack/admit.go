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
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/openabstractions/abstraction-identity/go/privatedir"
	digestfmt "github.com/openabstractions/abstraction-storage/go/digest"

	"github.com/openabstractions/abstraction-storage/go/modelfiles"
)

// ErrNotAdmitted: the package was never admitted as a representation of
// the object, or the archive file differs from the one admitted (INF-MP13).
var ErrNotAdmitted = errors.New("modelpack: the package is not admitted")

// errOtherBytes: the archive's bytes hash to another digest than the one
// vouched for. It wraps with modelfiles.ErrDigest; a pack tells it from an
// index that differs from OA's record (INF-MP15).
var errOtherBytes = errors.New("the archive holds other bytes")

// Admission is OA's record that the archive of bytes digest Archive is an
// admitted representation of the object of decoded digest Object (INF-MP13):
// the archive file's absolute Path and Identity (its volume, file ID and
// last-write time), its Size, the "sha256:" digest of its index entry's
// bytes, the Entry holding the object, and How it was admitted: "vouched",
// its bytes matched a digest the catalogue vouches for, "decoded", a whole
// decode hashed to Object, or "packed", OA's own pack wrote it from the
// proven object, checked every unit and span as it wrote, and a whole decode
// hashed to Object (INF-MP15).
type Admission struct {
	Archive     string `json:"archive"`
	Object      string `json:"object"`
	Path        string `json:"path"`
	Identity    string `json:"identity"`
	Size        int64  `json:"size"`
	IndexDigest string `json:"index_digest"`
	Entry       string `json:"entry"`
	How         string `json:"how"`
}

// How an archive was admitted.
const (
	AdmittedVouched = "vouched"
	AdmittedDecoded = "decoded"
	AdmittedPacked  = "packed"
)

// admissionFile is an admission as stored.
type admissionFile struct {
	Version int `json:"version"`
	Admission
}

// maxAdmissionBytes bounds one admission file.
const maxAdmissionBytes = 64 << 10

// admissionTemp starts the name of an admission Put is still writing.
const admissionTemp = ".admission-"

// Admissions is the folder in the provider host's private state that holds
// OA's admissions, one file per archive and object (INF-MP13). The folder is
// private to this account (privatedir), as the span records are (INF-MS7).
type Admissions struct {
	dir string
	mu  sync.Mutex
}

// OpenAdmissions opens, and creates when needed, the admission folder dir,
// an absolute path in the provider host's private state, through
// privatedir: a folder that is a file or a link, that another principal
// owns, or that is open beyond this account is refused. It removes the
// partly written admissions a killed writer left, each older than
// staleAdmissionAge.
func OpenAdmissions(dir string) (*Admissions, error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("modelpack: the admission folder must be an absolute path")
	}
	if err := privatedir.Ensure(dir); err != nil {
		return nil, fmt.Errorf("modelpack: the admission folder: %w", err)
	}
	stale, err := filepath.Glob(filepath.Join(dir, admissionTemp+"*"))
	if err != nil {
		return nil, err
	}
	for _, p := range stale {
		// The runtime's packer may be writing this file now: only one older
		// than staleAdmissionAge is a killed writer's. One that cannot
		// be removed stays; nothing reads it.
		if info, err := os.Lstat(p); err == nil && time.Since(info.ModTime()) > staleAdmissionAge {
			//unchecked: a partly written admission that stays is never read
			os.Remove(p)
		}
	}
	return &Admissions{dir: filepath.Clean(dir)}, nil
}

// path names the file of the admission of archive for object.
func (d *Admissions) path(archive, object string) (string, error) {
	if !digestfmt.Valid(archive) || !digestfmt.Valid(object) {
		return "", fmt.Errorf("modelpack: admission of %q for %q: not two sha256 digests", archive, object)
	}
	key := sha256.Sum256([]byte(archive + "\n" + object))
	return filepath.Join(d.dir, hex.EncodeToString(key[:])+".json"), nil
}

// Lookup answers the admission of archive for object. A missing admission,
// and one that does not parse or names another archive or object, is
// answered as none: the package is admitted again before it loads.
func (d *Admissions) Lookup(archive, object string) (Admission, bool) {
	p, err := d.path(archive, object)
	if err != nil {
		return Admission{}, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	f, err := os.Open(p)
	if err != nil {
		return Admission{}, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxAdmissionBytes+1))
	if err != nil || len(data) > maxAdmissionBytes {
		return Admission{}, false
	}
	var af admissionFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&af) != nil || af.Version != 1 || af.Archive != archive || af.Object != object ||
		!filepath.IsAbs(af.Path) || af.Identity == "" || af.Size <= 0 || !digestfmt.Valid(af.IndexDigest) || af.Entry == "" ||
		(af.How != AdmittedVouched && af.How != AdmittedDecoded && af.How != AdmittedPacked) {
		return Admission{}, false
	}
	return af.Admission, true
}

// put writes a, replacing any admission of the same archive and object.
func (d *Admissions) put(a Admission) error {
	p, err := d.path(a.Archive, a.Object)
	if err != nil {
		return err
	}
	data, err := json.Marshal(admissionFile{Version: 1, Admission: a})
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	tmp, err := os.CreateTemp(d.dir, admissionTemp+"*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	err = errors.Join(err, tmp.Sync(), tmp.Close())
	if err == nil {
		err = os.Rename(tmp.Name(), p)
	}
	if err != nil {
		//unchecked: removing a partly written admission of this call; the write error is what the caller is told
		os.Remove(tmp.Name())
		return fmt.Errorf("modelpack: writing the admission of %s: %w", a.Archive, err)
	}
	return nil
}

// AdmitOptions are Admit's inputs beside the archive: Object, the decoded
// digest the catalogue names the model file by; Archive, when not empty,
// the archive's bytes digest the catalogue vouches for as a representation
// of Object; Packed, set only by OA's own pack (PackOnIngest), when Archive
// is the bytes digest that pack computed as it wrote the archive and the
// package is to be decoded whole once; and Workers for a decode.
type AdmitOptions struct {
	Object  string
	Archive string
	Packed  bool
	Workers int
}

// Admit verifies once that the OA model archive at file, an absolute path,
// represents the object o.Object, and records it (INF-MP13). It runs off the
// load path, when the package enters OA's store. It holds the file open with
// writes refused where the platform allows, hashes all of its bytes, and
// with o.Archive refuses other bytes (modelfiles.ErrDigest) before it parses
// anything. It then reads the archive with ReadZip's checks and refuses one
// holding no file of o.Object (modelfiles.ErrDigest), a file of delta units
// (errors.ErrUnsupported; deltas stay out of 0.9.0), and an index whose spans
// differ from OA's existing record of the object (modelfiles.ErrDigest).
// Without o.Archive it decodes the whole object and refuses it unless every
// span and the whole object hash to the index's digests (Restore), and then
// records the index's spans as OA's span record of the object when none
// exists. A vouched package is not decoded and writes no span record: only
// OA's own hashing makes one, and the first proof of its first load does
// (INF-MS10). A packed admission (o.Packed) refuses other bytes than
// o.Archive as a vouched one does and is decoded whole as an unvouched one
// is, the span record written after the decode when none exists; it is
// recorded as "packed". It then records the admission, bound to the file's
// path and identity. A load trusts it (FillAdmitted).
func Admit(ctx context.Context, adm *Admissions, records *modelfiles.SpanRecords, file string, o AdmitOptions) (Admission, error) {
	if adm == nil || records == nil {
		return Admission{}, errors.New("modelpack: admission needs OA's admissions and span records")
	}
	if !filepath.IsAbs(file) {
		return Admission{}, fmt.Errorf("%w: %s: not an absolute path", ErrCorrupt, file)
	}
	if err := modelfiles.CheckDigest(o.Object); err != nil {
		return Admission{}, err
	}
	if o.Archive != "" {
		if err := modelfiles.CheckDigest(o.Archive); err != nil {
			return Admission{}, err
		}
	}
	if o.Packed && o.Archive == "" {
		return Admission{}, errors.New("modelpack: a packed admission needs the bytes digest its pack wrote")
	}
	f, err := openPinned(file)
	if err != nil {
		return Admission{}, fmt.Errorf("modelpack: opening %s for admission: %w", file, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return Admission{}, fmt.Errorf("%w: %s: not a regular file (%v)", ErrCorrupt, file, err)
	}
	size := st.Size()
	identity, err := fileIdentity(f)
	if err != nil {
		return Admission{}, fmt.Errorf("modelpack: the identity of %s: %w", file, err)
	}
	h := sha256.New()
	if _, err := io.Copy(h, &ctxReader{ctx: ctx, r: io.NewSectionReader(f, 0, size)}); err != nil {
		return Admission{}, fmt.Errorf("modelpack: hashing %s: %w", file, err)
	}
	bytesDigest := digestfmt.Hex(h.Sum(nil))
	if o.Archive != "" && bytesDigest != o.Archive {
		return Admission{}, fmt.Errorf("%w: %w: %s holds %s, the catalogue vouches for %s", modelfiles.ErrDigest, errOtherBytes, file, bytesDigest, o.Archive)
	}
	archive, err := readZip(f, size, file)
	if err != nil {
		return Admission{}, err
	}
	a, ok := archive.Lookup(o.Object)
	if !ok {
		return Admission{}, fmt.Errorf("%w: %s holds no object %s", modelfiles.ErrDigest, file, o.Object)
	}
	if a.Index.Base != nil {
		return Admission{}, fmt.Errorf("modelpack: %s holds %s as delta units: %w", file, o.Object, errors.ErrUnsupported)
	}
	rec, recorded := records.Lookup(o.Object)
	if recorded && (rec.Length != a.Index.Length || !slices.Equal(rec.Spans, a.Index.Spans)) {
		return Admission{}, fmt.Errorf("%w: the index of %s in %s differs from OA's record of it", modelfiles.ErrDigest, o.Object, file)
	}
	how := AdmittedVouched
	switch {
	case o.Packed:
		how = AdmittedPacked
	case o.Archive == "":
		how = AdmittedDecoded
	}
	if how != AdmittedVouched {
		// The decode proves the package's units give the object of digest
		// o.Object span by span, whatever bytes the pack read.
		src := io.NewSectionReader(f, a.Extent.Offset, a.Extent.Packed)
		if err := Restore(ctx, io.Discard, src, a.Index, o.Workers); err != nil {
			return Admission{}, fmt.Errorf("modelpack: admitting %s from %s: %w", o.Object, file, err)
		}
	}
	if !recorded && how != AdmittedVouched {
		// The pinned handle kept writers out through the decode, so the
		// record names the package as it was decoded.
		rec := modelfiles.SpanRecord{Digest: o.Object, Length: a.Index.Length, Spans: a.Index.Spans}
		if binding, err := modelfiles.FileBinding(f.Fd()); err == nil {
			rec.Bindings = []string{binding}
		}
		if err := records.Put(ctx, rec); err != nil {
			return Admission{}, err
		}
	}
	out := Admission{Archive: bytesDigest, Object: o.Object, Path: filepath.Clean(file), Identity: identity, Size: size,
		IndexDigest: archive.IndexDigest, Entry: a.Entry, How: how}
	if err := adm.put(out); err != nil {
		return Admission{}, err
	}
	return out, nil
}

// ctxReader stops a long read when its context ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// FillAdmitted places the object of digest, held in the admitted archive
// whose bytes digest is archive, in a new section with no hash on the path
// to the loan (INF-MP13, INF-MS10). It reads the archive at the path its
// admission names and refuses (ErrNotAdmitted), before a section exists
// and with release called once, a package with no admission, an archive
// file whose identity, size, index bytes or entry for digest differ from
// the admitted ones, and OA's span record of the object where it differs
// from the admitted index. The archive is read with ReadZip's checks on
// every load, and units decode as FillZipWith decodes them, o.Device
// included, with every escape applied. The section is lent at once and
// reports Proven false: the caller runs Section.Prove after the loan, at
// idle priority, and a failed proof marks the section damaged. With no span
// record of the object, as after a vouched admission, that proof also
// hashes the whole object and writes the record. o.Base is not used: an
// admitted object has no delta units. release, when not nil, is called
// exactly once.
func FillAdmitted(ctx context.Context, adm *Admissions, records *modelfiles.SpanRecords, archive, digest string, o FillOptions) (*modelfiles.Section, error) {
	report := o.Report
	if report == nil {
		report = new(FillReport)
	}
	*report = FillReport{}
	a, err := admittedFile(adm, records, archive, digest)
	if err == nil && o.Length > 0 && a.Index.Length != o.Length {
		err = fmt.Errorf("%w: the index of %s holds %d bytes, the caller counted %d", ErrNotAdmitted, digest, a.Index.Length, o.Length)
	}
	if err != nil {
		if o.Release != nil {
			o.Release()
		}
		return nil, err
	}
	dev := pickDevice(ctx, o, a.Index.Chunks, report)
	if dev != nil {
		defer dev.Done()
	}
	fill := func(ctx context.Context, src modelfiles.Extent, digest string, decode modelfiles.FedDecoder, release func()) (*modelfiles.Section, error) {
		if o.Fed {
			return records.FillAdmittedFed(ctx, src, digest, a.Index.Spans, decode, release)
		}
		return records.FillAdmitted(ctx, src, digest, a.Index.Spans, func(ctx context.Context, view []byte, spans []string) (func(int) func([]byte), error) {
			return decode(ctx, view, spans, nil)
		}, release)
	}
	return decodeFill(ctx, fill, a, digest, o.Workers, report, nil, dev, fillLogf(o), o.Release)
}

// admittedFile reads the archive admitted for digest under archive, at the
// path its admission names, and returns its file of digest when the file,
// its index and OA's span record of the object, where one exists, are the
// admitted ones.
func admittedFile(adm *Admissions, records *modelfiles.SpanRecords, archive, digest string) (ArchiveFile, error) {
	a, f, err := admittedOpen(adm, records, archive, digest, os.Open)
	if f != nil {
		//unchecked: closing this call's read-only handle
		f.Close()
	}
	return a, err
}

// admittedOpen is admittedFile through a handle open makes, which it
// returns open when every check passes.
func admittedOpen(adm *Admissions, records *modelfiles.SpanRecords, archive, digest string,
	open func(string) (*os.File, error)) (_ ArchiveFile, _ *os.File, err error) {
	if adm == nil || records == nil {
		return ArchiveFile{}, nil, errors.New("modelpack: an admitted fill needs OA's admissions and span records")
	}
	rec, ok := adm.Lookup(archive, digest)
	if !ok {
		return ArchiveFile{}, nil, fmt.Errorf("%w: %s as %s", ErrNotAdmitted, archive, digest)
	}
	f, err := open(rec.Path)
	if err != nil {
		return ArchiveFile{}, nil, fmt.Errorf("%w: %s: %w", ErrNotAdmitted, rec.Path, err)
	}
	defer func() {
		if err != nil {
			//unchecked: closing this call's read-only handle on a refusal
			f.Close()
		}
	}()
	st, cause := f.Stat()
	var refusal string
	switch {
	case cause != nil:
		refusal = "reading the archive " + rec.Path
	case !st.Mode().IsRegular():
		refusal = rec.Path + " is not a regular file"
	default:
		identity, idErr := fileIdentity(f)
		if idErr != nil {
			refusal = "identifying the archive " + rec.Path
			cause = idErr
		} else if identity != rec.Identity || st.Size() != rec.Size {
			refusal = fmt.Sprintf("%s changed since it was admitted as %s", rec.Path, archive)
		}
	}
	if cause != nil {
		return ArchiveFile{}, nil, fmt.Errorf("%w: %s: %w", ErrNotAdmitted, refusal, cause)
	}
	if refusal != "" {
		return ArchiveFile{}, nil, fmt.Errorf("%w: %s", ErrNotAdmitted, refusal)
	}
	read, err := readZip(f, st.Size(), rec.Path)
	if err != nil {
		return ArchiveFile{}, nil, err
	}
	if read.IndexDigest != rec.IndexDigest {
		return ArchiveFile{}, nil, fmt.Errorf("%w: the index of %s changed since it was admitted as %s", ErrNotAdmitted, rec.Path, archive)
	}
	a, ok := read.Lookup(digest)
	if !ok || a.Entry != rec.Entry || a.Index.Base != nil {
		return ArchiveFile{}, nil, fmt.Errorf("%w: %s holds %s in another entry than the admitted %q", ErrNotAdmitted, rec.Path, digest, rec.Entry)
	}
	if spans, ok := records.Lookup(digest); ok && (spans.Length != a.Index.Length || !slices.Equal(spans.Spans, a.Index.Spans)) {
		return ArchiveFile{}, nil, fmt.Errorf("%w: OA's span record of %s differs from the admitted index", ErrNotAdmitted, digest)
	}
	return a, f, nil
}

// ErrEncoded: the admitted entry holds encoded units, and its bytes reach an
// engine through a fill alone.
var ErrEncoded = errors.New("modelpack: the entry holds encoded units")

// ErrNotLocal: the package file is not on a local volume, and its entry
// is lent through a fill alone (security review of stage P: a network
// volume's file can change from another machine under a loan made with no
// hash).
var ErrNotLocal = errors.New("modelpack: the package is not on a local volume")

// ErrUnrecorded: OA holds no span record of the object yet, as after a
// vouched admission. The entry is then lent through a fill whose first proof
// hashes it whole (INF-MS10).
var ErrUnrecorded = errors.New("modelpack: OA holds no span record of the object")

// Region is an admitted entry whose units are all stored, lent as a region
// of the archive file (INF-MP17). File holds the archive open with other
// writers and deleters refused on Windows, and the object's bytes are its
// Length bytes at Offset. Close it once the loan ends.
type Region struct {
	File           *os.File
	Offset, Length int64
}

// Close lets the archive file go.
func (r Region) Close() error {
	if r.File == nil {
		return nil
	}
	return r.File.Close()
}

// AdmittedRegion opens the archive admitted for digest under archive as a
// region of its file, for a file-fd loan of a STORED entry (rulings
// 2026-11-22 §2, "Loans"; INF-MP17). It checks the file as FillAdmitted
// does, through one handle that refuses other writers and deleters on
// Windows and stays open in the Region. It refuses a package file that is
// not on a local volume (ErrNotLocal), an entry holding an encoded unit
// (ErrEncoded), stored units that are not the object's bytes in order
// (ErrCorrupt), and an object OA holds no span record of (ErrUnrecorded): a
// region is lent with no hash, so its bytes are ones an admission's decode
// or a first proof hashed, on a volume only this machine writes. The
// region's own proof runs after the loan (Loader.ProveRegion).
func AdmittedRegion(adm *Admissions, records *modelfiles.SpanRecords, archive, digest string) (Region, error) {
	a, f, err := admittedOpen(adm, records, archive, digest, openPinned)
	if err != nil {
		return Region{}, err
	}
	fail := func(err error) (Region, error) {
		//unchecked: closing this call's read-only handle on a refusal
		f.Close()
		return Region{}, err
	}
	if err := localVolume(f, a.Extent.Path); err != nil {
		return fail(fmt.Errorf("%w: %s: %v", ErrNotLocal, a.Extent.Path, err))
	}
	var at int64
	for _, c := range a.Index.Chunks {
		if c.Encoding != EncodingStored {
			return fail(fmt.Errorf("%w: %s holds %s units", ErrEncoded, a.Entry, c.Encoding))
		}
		if c.Offset != at || c.PackedOffset != at || c.Packed != c.Length || c.Transform != "" {
			return fail(fmt.Errorf("%w: %s: the stored unit at %d is not the object's bytes in order", ErrCorrupt, a.Entry, c.Offset))
		}
		at += c.Length
	}
	if at != a.Index.Length || a.Extent.Packed != a.Index.Length {
		return fail(fmt.Errorf("%w: %s: the stored units hold %d of %d bytes", ErrCorrupt, a.Entry, at, a.Index.Length))
	}
	if _, ok := records.Lookup(digest); !ok {
		return fail(fmt.Errorf("%w: %s", ErrUnrecorded, digest))
	}
	return Region{File: f, Offset: a.Extent.Offset, Length: a.Index.Length}, nil
}

// staleAdmissionAge is how old a partly written admission must be before
// opening its folder removes it: a writer finishes one in far less, so an
// older one is a killed writer's (INF-MP13).
const staleAdmissionAge = time.Hour
