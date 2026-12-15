package modelpack

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	digestfmt "github.com/openabstractions/abstraction-storage/go/digest"
	"github.com/openabstractions/abstraction-storage/go/modelfiles"

	"github.com/openabstractions/abstraction-identity/fileid"
)

// A plain file that left (INF-MP16, "A plain file that left"; rulings
// 2026-11-22 §2, "Which copy is kept"). Once the runtime removed a plain
// file its proven package replaced, a load that cannot fill a section from
// the package still loads: the provider host decodes the package again into
// a plain file where the file was placed, and the catalogue records that
// file as read by path, so it stays from then on. A package a proof found
// damaged is never decoded into a plain file; its model loads from the
// download archive, which reaches the NAS, or waits for a new download.

// ErrNoPackage: OA's model store holds no admitted package of the object to
// decode a plain file from, or its package failed a proof. The loader
// logged why.
var ErrNoPackage = errors.New("modelpack: no admitted package of the object")

// restoreTemp starts the name of a plain file RestorePlain is writing, in
// the folder of the file it restores.
const restoreTemp = ".oa-restore-"

// restoreStale is the age past which a partly written plain file a killed
// restore left is removed by the next restore in its folder: a restore
// writes at disk speed, so no running restore of a model file is this old.
const restoreStale = 6 * time.Hour

// RestorePlain decodes object's admitted package into a new plain file at
// path, of size bytes, for a load that cannot fill a section from the
// package: an engine with no sections, or a section the memory count
// refused. path must be absolute, its folder must exist, and no file may
// stand there: a restore never replaces a file. The package is read through
// a handle that refuses other writers on Windows, every span and the whole
// object are hashed against the package's index as the bytes pass
// (Restore), and the file is written under a temporary name in path's
// folder and given its name only once it is complete. The folder's volume
// must hold the file and a margin (CheckSpace, or restoreMargin beside it
// by default). A decode that finds other bytes marks the package damaged
// (MarkDamaged). The restored file is recorded as read by path by reader,
// so the catalogue keeps it from then on. It is returned open through a
// handle that refuses other writers on Windows, checked to be the file the
// restore wrote, so a caller can lend the proven bytes; the caller closes
// it. Every outcome is logged.
func (l *Loader) RestorePlain(ctx context.Context, object, path string, size int64, reader string) (*os.File, error) {
	if !digestfmt.Valid(object) || size <= 0 || !filepath.IsAbs(path) || strings.IndexByte(path, 0) >= 0 {
		return nil, fmt.Errorf("modelpack: a plain file of %q at %q is out of bounds", object, path)
	}
	path = filepath.Clean(path)
	l.restoring.Lock()
	defer l.restoring.Unlock()
	if _, err := os.Lstat(path); err == nil {
		return nil, fmt.Errorf("modelpack: %s: %w; a restore never replaces a file", path, fs.ErrExist)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	r, ok := l.Package(object)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoPackage, object)
	}
	f, err := l.restorePlain(ctx, r, object, path, size)
	switch {
	case err == nil:
		l.o.Logf("%s: %s: its plain file was missing at %s; it was decoded again from package %s and stays, read by path by %s",
			l.o.Name, object, path, r.Digest, reader)
		l.settleProof(r, object, nil, diskProof(object), nil)
		l.ReadsByPath(object, path, size, reader)
	case errors.Is(err, fs.ErrExist):
		l.o.Logf("%s: %s: a file came to stand at %s during its restore; it is left as it is", l.o.Name, object, path)
	case ctx.Err() != nil:
		l.o.Logf("%s: %s: the restore of its plain file stopped: %v", l.o.Name, object, err)
	case errors.Is(err, modelfiles.ErrDigest) || errors.Is(err, ErrCorrupt):
		l.o.Logf("%s: %s: its plain file could not be decoded again from package %s: %v", l.o.Name, object, r.Digest, err)
		l.settleProof(r, object, err, nil, nil)
	default:
		l.o.Logf("%s: %s: its plain file could not be decoded again from package %s: %v", l.o.Name, object, r.Digest, err)
	}
	return f, err
}

// restoreMargin is the free space a restore leaves on the volume beside the
// file it writes, when the loader names no CheckSpace: other programs'
// writes there go on.
const restoreMargin = 2 << 30

// restorePlain writes the plain file of object from package r at path and
// returns it open, pinned.
func (l *Loader) restorePlain(ctx context.Context, r Representation, object, path string, size int64) (_ *os.File, err error) {
	a, f, err := admittedOpen(l.admissions, l.records, r.Digest, object, openPinned)
	if err != nil {
		return nil, err
	}
	//unchecked: closing this call's read-only handle
	defer f.Close()
	if a.Index.Length != size {
		return nil, fmt.Errorf("%w: package %s holds %d bytes of %s, the load %d", ErrCorrupt, r.Digest, a.Index.Length, object, size)
	}
	dir := filepath.Dir(path)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("modelpack: the folder of %s: %v", path, errors.Join(err, notDir(st)))
	}
	l.sweepRestores(dir)
	check := l.o.CheckSpace
	if check == nil {
		check = func(dir string, n int64) error { return freeSpace(dir, n+restoreMargin) }
	}
	if err := check(dir, size); err != nil {
		return nil, fmt.Errorf("modelpack: no room for the plain file in %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, restoreTemp+"*")
	if err != nil {
		return nil, err
	}
	defer func() {
		//unchecked: removing this call's partly written temporary name, or the second name of the linked file
		os.Remove(tmp.Name())
	}()
	err = RestoreWithBase(ctx, tmp, io.NewSectionReader(f, a.Extent.Offset, a.Extent.Packed), a.Index, ProvenBase{}, l.o.Workers)
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return nil, err
	}
	// The identity is read once the file is closed, when its last write
	// time stands.
	written, err := identityOf(tmp.Name())
	if err != nil {
		return nil, err
	}
	if err := nameRestored(tmp.Name(), path); err != nil {
		return nil, err
	}
	//unchecked: the temporary name leaves before the file is pinned, which refuses deleters
	os.Remove(tmp.Name())
	// The name is pinned and checked to hold the file the restore wrote:
	// a file put in its place meanwhile is refused.
	pinned, err := openPinned(path)
	if err != nil {
		return nil, err
	}
	if got, err := fileIdentity(pinned); err != nil || got != written {
		//unchecked: closing this call's handle on a refusal
		pinned.Close()
		return nil, fmt.Errorf("%w: %s changed after its restore (%v)", ErrCorrupt, path, err)
	}
	return pinned, nil
}

// nameRestored gives the complete file at tmp the name path, and fails
// when a file stands there: no file is ever replaced. A link names it; on a
// volume with no hard links the file is moved without replacing
// (moveNoReplace).
func nameRestored(tmp, path string) error {
	err := os.Link(tmp, path)
	if err == nil || errors.Is(err, fs.ErrExist) {
		return err
	}
	if moved := moveNoReplace(tmp, path); moved == nil || errors.Is(moved, fs.ErrExist) {
		return moved
	}
	return err
}

// sweepRestores removes the partly written plain files a killed restore
// left in dir, once they are older than any running restore.
func (l *Loader) sweepRestores(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), restoreTemp) {
			continue
		}
		p := filepath.Join(dir, e.Name())
		st, err := os.Lstat(p)
		if err != nil || !st.Mode().IsRegular() || time.Since(st.ModTime()) < restoreStale {
			continue
		}
		if err := os.Remove(p); err != nil {
			l.o.Logf("%s: a partly written plain file stays, it could not be removed: %v", l.o.Name, err)
		}
	}
}

func notDir(st fs.FileInfo) error {
	if st != nil && !st.IsDir() {
		return errors.New("not a folder")
	}
	return nil
}

// RecordPathReadOf records the file at path as read by path in every entry
// one of whose plain files is that file: the same path, or the same file
// identity under another name (a hard link). It names no digest, so an
// engine that reads a model with no content pin records it without
// hashing (INF-MP16, "Recorded path readers"). It reports the objects
// recorded; a file no entry holds records nothing.
func (c *Catalogue) RecordPathReadOf(path string) ([]string, error) {
	if !filepath.IsAbs(path) || strings.IndexByte(path, 0) >= 0 {
		return nil, fmt.Errorf("modelpack: a path-read file at %q is out of bounds", path)
	}
	path = filepath.Clean(path)
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is no regular file (%v)", ErrCorrupt, path, err)
	}
	identity, err := fileIdentity(f)
	if err != nil {
		return nil, err
	}
	names, err := filepath.Glob(filepath.Join(c.o.Dir, "*.json"))
	if err != nil {
		return nil, err
	}
	var objects []string
	var failures []error
	for _, name := range names {
		object := digestfmt.Prefix + strings.TrimSuffix(filepath.Base(name), ".json")
		if !digestfmt.Valid(object) {
			continue
		}
		e, ok := c.Lookup(object)
		if !ok {
			continue
		}
		sameFile, samePlace := false, false
		for _, r := range e.Representations {
			if r.Kind != KindPlain {
				continue
			}
			sameFile = sameFile || (r.Identity == identity && r.Size == st.Size())
			samePlace = samePlace || samePath(r.Path, path)
		}
		switch {
		case sameFile:
			// The very file the entry holds, under this name too: the name
			// is recorded with it.
			rep := Representation{Kind: KindPlain, Digest: object, Size: st.Size(), Path: path, Identity: identity}
			err = c.record(object, e.Length, true, rep)
		case samePlace:
			// Another file at a recorded name holds bytes nobody hashed: the
			// entry is read by path, and its representations stay as they
			// were recorded.
			err = c.record(object, e.Length, true)
		default:
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		objects = append(objects, object)
	}
	return objects, errors.Join(failures...)
}

// RecordName records the file at path as another name of a plain file the
// catalogue holds: each entry one of whose plain files has that file's
// identity and size gains a plain representation at path (INF-MP16,
// "Names of one file"). The runtime records each name LinkResult gives a
// download's result this way, so a removal can take every name of the
// file. Path readers stay as the entry says. It reports the objects
// recorded; a file no entry holds records nothing.
func (c *Catalogue) RecordName(path string) ([]string, error) {
	if !filepath.IsAbs(path) || strings.IndexByte(path, 0) >= 0 {
		return nil, fmt.Errorf("modelpack: a name at %q is out of bounds", path)
	}
	path = filepath.Clean(path)
	// Only a regular file is opened: an open of a FIFO outside Windows
	// would wait for a writer.
	if st, err := os.Lstat(path); err != nil {
		return nil, err
	} else if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is no regular file", ErrCorrupt, path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is no regular file (%v)", ErrCorrupt, path, err)
	}
	identity, err := fileIdentity(f)
	if err != nil {
		return nil, err
	}
	names, err := filepath.Glob(filepath.Join(c.o.Dir, "*.json"))
	if err != nil {
		return nil, err
	}
	var objects []string
	var failures []error
	for _, name := range names {
		object := digestfmt.Prefix + strings.TrimSuffix(filepath.Base(name), ".json")
		if !digestfmt.Valid(object) {
			continue
		}
		e, ok := c.Lookup(object)
		at := -1
		if ok {
			at = slices.IndexFunc(e.Representations, func(r Representation) bool {
				return r.Kind == KindPlain && sameFileOf(r.Identity, identity) && r.Size == st.Size()
			})
		}
		if at < 0 {
			continue
		}
		// Another name of a file is that file: it is as damaged as the
		// name recorded first.
		held := e.Representations[at]
		rep := Representation{Kind: KindPlain, Digest: object, Size: st.Size(), Path: path, Identity: identity, Damaged: held.Damaged}
		if err := c.record(object, e.Length, false, rep); err != nil {
			failures = append(failures, err)
			continue
		}
		objects = append(objects, object)
	}
	return objects, errors.Join(failures...)
}

// ReadsByPathAt records that engine reads the file at path by its path,
// with no digest named: each catalogue entry holding that file is recorded
// as read by path (RecordPathReadOf). It logs what it recorded.
func (l *Loader) ReadsByPathAt(path, engine string) {
	objects, err := l.catalogue.RecordPathReadOf(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		l.o.Logf("%s: %s read by path by %s is not recorded: %v", l.o.Name, path, engine, err)
	}
	for _, object := range objects {
		l.o.Logf("%s: %s is read by path by %s; its plain file stays", l.o.Name, object, engine)
	}
}

// samePath reports two cleaned absolute paths that name one file, as
// fileid compares path names.
func samePath(a, b string) bool {
	return fileid.SamePathName(filepath.Clean(a), filepath.Clean(b))
}
