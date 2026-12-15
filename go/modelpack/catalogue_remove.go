package modelpack

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	digestfmt "github.com/openabstractions/abstraction-storage/go/digest"
)

// A person's removal of one model file from OA's model store (storage
// STO-W16 and INF-MP16, "Removal"). The settle pass and this removal take
// the folder's lock for each entry, so they never both decide over one
// entry: a pass after a removal finds no entry, and a removal after a pass
// finds the plain names gone and passes over them.

// ErrReadByPath refuses the removal of a model an app reads by its path:
// that app owns the file. Its plain files and packages all stay.
var ErrReadByPath = errors.New("modelpack: an app reads the model file by its path")

// ErrHeldOpen reports a model file whose removal stopped at a file another
// program holds open, or a catalogue another writer held past the caller's
// deadline. What was removed before it is gone; the entry keeps the rest.
var ErrHeldOpen = errors.New("modelpack: a program holds the model file open")

// ErrChanged refuses a removal whose entry no longer matches what the
// caller observed. Nothing is removed.
var ErrChanged = errors.New("modelpack: the model file changed since it was checked")

// ErrStopped reports a removal that stopped at a file it could not delete
// for another reason than an open handle. What was removed before it is
// gone; the entry keeps the rest.
var ErrStopped = errors.New("modelpack: a model file could not be removed")

// Entries lists every entry the catalogue reads, in digest order. An entry
// that does not read is passed over, as Lookup passes over it.
func (c *Catalogue) Entries() ([]CatalogueEntry, error) {
	names, err := filepath.Glob(filepath.Join(c.o.Dir, "*.json"))
	if err != nil {
		return nil, err
	}
	var out []CatalogueEntry
	for _, name := range names {
		object := digestfmt.Prefix + strings.TrimSuffix(filepath.Base(name), ".json")
		if !digestfmt.Valid(object) {
			continue
		}
		if e, ok := c.Lookup(object); ok {
			out = append(out, e)
		}
	}
	return out, nil
}

// OnDisk is the bytes e's files hold now: each plain file once, however
// many names it has, and each package. A representation whose file is gone
// or holds another file counts nothing.
func (e CatalogueEntry) OnDisk() int64 {
	var total int64
	for _, names := range plainFiles(e.Representations) {
		if slices.ContainsFunc(names, func(r Representation) bool { return sameIdentity(r.Path, r.Identity, r.Size) }) {
			total += names[0].Size
		}
	}
	for _, r := range e.Representations {
		if r.Kind == KindArchive && sameIdentity(r.Path, r.Identity, r.Size) {
			total += r.Size
		}
	}
	return total
}

// ModelRemoval is what Remove did: the files it removed and their bytes.
type ModelRemoval struct {
	Removed []string
	Bytes   int64
}

// lockWithin takes the catalogue's lock, as lock does, polling until ctx
// ends; a lock another writer holds past the deadline answers ErrHeldOpen.
func (c *Catalogue) lockWithin(ctx context.Context) (func(), error) {
	for {
		if c.mu.TryLock() {
			unlock, held, err := tryLockFolder(filepath.Join(c.o.Dir, catalogueLock))
			if err != nil {
				c.mu.Unlock()
				return nil, fmt.Errorf("modelpack: the catalogue's lock: %w", err)
			}
			if held {
				return func() {
					unlock()
					c.mu.Unlock()
				}, nil
			}
			c.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: another writer held the catalogue: %v", ErrHeldOpen, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Remove removes every file of object: each plain file with all its
// recorded names, then each package. Under the catalogue's lock it first
// asks matches whether the entry is still the one the caller observed;
// false answers ErrChanged and removes nothing. Then, still under the lock
// and before any file goes, it runs ready, whose error ends the removal
// with nothing removed: the caller's last check that nothing uses the
// model now. It refuses, removing
// nothing, when the entry is read by path or a path-reading app reads one
// of its plain files now (ErrReadByPath), and answers os.ErrNotExist for an
// object the catalogue does not hold. A name that holds another file than
// the one recorded is never removed and stays in the entry. A file another
// program holds open stops the removal there (ErrHeldOpen), and any other
// failure to delete stops it too (ErrStopped); the entry then keeps what
// remains, so the model stays loadable from it, and Removal reports what
// went. The entry goes once nothing of it remains. The lock is waited for
// until ctx ends. A catalogue opened with KeepPlain removes nothing.
func (c *Catalogue) Remove(ctx context.Context, object string, matches func(CatalogueEntry) bool, ready func() error) (ModelRemoval, error) {
	if c.o.KeepPlain {
		return ModelRemoval{}, errors.New("modelpack: a provider host's catalogue removes no file")
	}
	path, err := c.path(object)
	if err != nil {
		return ModelRemoval{}, err
	}
	unlock, err := c.lockWithin(ctx)
	if err != nil {
		return ModelRemoval{}, err
	}
	defer unlock()
	e, ok := c.lookup(object)
	if !ok {
		return ModelRemoval{}, os.ErrNotExist
	}
	if matches != nil && !matches(e) {
		return ModelRemoval{}, ErrChanged
	}
	if e.PathReaders {
		return ModelRemoval{}, ErrReadByPath
	}
	// Every name is checked before any file goes, so a refusal leaves the
	// model whole.
	files := plainFiles(e.Representations)
	for _, names := range files {
		for _, r := range names {
			if sameIdentity(r.Path, r.Identity, r.Size) && (c.o.PathReaders == nil || c.o.PathReaders(r.Path)) {
				return ModelRemoval{}, fmt.Errorf("%w: %s", ErrReadByPath, r.Path)
			}
		}
	}
	if ready != nil {
		if err := ready(); err != nil {
			return ModelRemoval{}, err
		}
	}
	var done ModelRemoval
	var kept []Representation
	var stop error
	keep := func(r Representation) { kept = append(kept, r) }
	stopAt := func(r Representation, what string, err error) {
		c.o.Logf("modelpack: %s: the %s %s stays: %v", object, what, r.Path, err)
		if inUse(err) {
			stop = fmt.Errorf("%w: %s", ErrHeldOpen, r.Path)
		} else {
			stop = fmt.Errorf("%w: %s: %v", ErrStopped, r.Path, err)
		}
	}
	for _, names := range files {
		var live []Representation
		for _, r := range names {
			switch {
			case stop != nil:
				keep(r)
			case sameIdentity(r.Path, r.Identity, r.Size):
				live = append(live, r)
			default:
				if _, err := os.Lstat(r.Path); !errors.Is(err, os.ErrNotExist) {
					c.o.Logf("modelpack: %s keeps the name %s: it holds another file than the one recorded", object, r.Path)
					keep(r)
				}
			}
		}
		c.dropLinkchecks(live)
		left := len(live)
		for i, r := range live {
			if err := removePlain(r, left); err != nil && !errors.Is(err, os.ErrNotExist) {
				stopAt(r, "plain file", err)
				kept = append(kept, live[i:]...)
				break
			}
			left--
			done.Removed = append(done.Removed, r.Path)
			if left == 0 {
				done.Bytes += r.Size
			}
		}
	}
	for _, r := range e.Representations {
		if r.Kind == KindPlain {
			continue
		}
		if stop != nil || r.Kind != KindArchive {
			keep(r)
			continue
		}
		if !sameIdentity(r.Path, r.Identity, r.Size) {
			if _, err := os.Lstat(r.Path); !errors.Is(err, os.ErrNotExist) {
				c.o.Logf("modelpack: %s keeps the package %s: it holds another file than the one recorded", object, r.Path)
				keep(r)
			}
			continue
		}
		if err := removePlain(r, 1); err != nil && !errors.Is(err, os.ErrNotExist) {
			stopAt(r, "package", err)
			keep(r)
			continue
		}
		done.Removed = append(done.Removed, r.Path)
		done.Bytes += r.Size
	}
	for _, p := range done.Removed {
		c.o.Logf("modelpack: %s: %s was removed at the person's request", object, p)
	}
	if stop != nil {
		c.o.Logf("modelpack: %s: the removal stopped after %d bytes; the entry keeps what remains", object, done.Bytes)
	}
	if len(kept) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return done, err
		}
	} else if len(kept) != len(e.Representations) {
		e.Representations = kept
		if err := c.put(e); err != nil {
			return done, err
		}
	}
	return done, stop
}
