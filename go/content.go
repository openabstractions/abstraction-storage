package storage

import (
	"errors"
	"fmt"
	cas "github.com/openabstractions/abstraction-cas/go"
	"github.com/openabstractions/abstraction-storage/go/layout"
	"log"
	"os"
	"path/filepath"
	"time"
)

// ContentStore is a store of our own, addressed by digest.
//
// It is the write half, and it is what stops an application inventing a
// destination. Before it, download.Sink{Partial, Final} were two strings every
// caller filled in by hand — so the download layer was pluggable about who
// fetches the bytes and hardcoded about where they land.
//
// Layout:
//
//	<root>/blobs/sha256-<hex>          the bytes, once committed
//	<root>/incoming/sha256-<hex>       a reservation, until it is
//	<root>/incoming/sha256-<hex>.<t>   one writer's reservation (Reserve)
//
// The same convention a common local model store uses, deliberately: this is not a new format, it is
// the one two of the four measured stores already agreed on independently. A
// tool that reads that store's blobs directory can read this one.
//
// # Why placing and committing are separate
//
// Place settles WHERE and writes nothing. The process that eventually puts bytes
// there may be a Windows service under its own account, or a daemon on a NAS,
// running long after the process that asked has exited — so a reservation has to
// be a location rather than an open file.
//
// Commit is the moment the bytes become findable. Until then Find must not
// return them, because a half-written blob under its final name is a corrupt
// blob that every other tool on the machine will now trust: it is named by a
// digest it does not have.
type ContentStore struct {
	name string
	root string
}

func NewContentStore(name, root string) (*ContentStore, error) {
	for _, sub := range []string{"blobs", "incoming"} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o755); err != nil {
			return nil, err
		}
	}
	c := &ContentStore{name: name, root: root}
	// Stopped writers' partial reservations go at open (STO-W18).
	c.sweepStopped(time.Now())
	return c, nil
}

func (c *ContentStore) Name() string { return c.name }

func (c *ContentStore) blob(hex string) string {
	return filepath.Join(c.root, "blobs", "sha256-"+hex)
}

func (c *ContentStore) incoming(hex string) string {
	return filepath.Join(c.root, "incoming", "sha256-"+hex)
}

func (c *ContentStore) Find(digest string) (Ref, bool) {
	hex := hexOf(digest)
	if hex == "" {
		return Ref{}, false
	}
	st, err := os.Stat(c.blob(hex))
	if err != nil || st.IsDir() {
		return Ref{}, false
	}
	return NewRef(c.name, digest, c.blob(hex), st.Size()), true
}

// Place reserves a location. If the bytes are already here it returns them
// instead, so asking for something twice does not start a second transfer — the
// same rule the download service applies to jobs, one layer down.
func (c *ContentStore) Place(digest string, size int64) (Ref, error) {
	hex := hexOf(digest)
	if hex == "" {
		// A caller that does not know the digest yet is a real case: some
		// sources only reveal it on the way past. But this store is addressed
		// BY digest, so it has nowhere to put those bytes, and saying so is
		// better than inventing a name they would have to be moved off later.
		return Ref{}, fmt.Errorf("%w: a content-addressed store needs a digest to place by", ErrNotFound)
	}
	if r, ok := c.Find(digest); ok {
		return r, nil
	}
	return NewRef(c.name, digest, c.incoming(hex), size), nil
}

// Commit makes placed bytes findable, and refuses to do it for bytes that are
// not there. It answers success only after the blobs directory flushed with
// the name in it, also for bytes already committed. A delivered reservation
// replaces a blob already under its digest name; both were flushed before
// their name appeared. A blob held open so that it cannot be replaced is the
// commit's outcome when its size matches the reservation's, and otherwise the
// reservation stays and the commit answers unavailable. A failed directory
// flush answers unavailable, and a writer that later finds the blob flushes
// the directory before it reports the blob.
//
// Writers of the same digest share one reservation. A writer that finds it
// read-only completes the commit with it. A writer that finds it renamed
// reports the other writer's blob. A writer that cannot open it keeps it and
// answers unavailable. Each writer answers success when the blob is committed,
// and otherwise the cause.
//
// A Ref from Reserve commits that writer's reservation alone (STO-W17).
func (c *ContentStore) Commit(r Ref) error {
	hex := hexOf(r.Digest)
	if hex == "" {
		return fmt.Errorf("%w: cannot commit without a digest", ErrNotFound)
	}
	if own, ok := c.reserved(r); ok {
		return c.commitReserved(r, own)
	}
	switch Locator(r) {
	case "", c.incoming(hex):
	case c.blob(hex):
		// A Ref naming the blob commits nothing new.
		return c.acknowledge(r)
	default:
		return fmt.Errorf("%w: %s names no reservation of this store", ErrNotFound, r.Digest)
	}
	from := c.incoming(hex)
	if _, err := os.Stat(from); err != nil {
		if errors.Is(err, os.ErrNotExist) || reservationGone(from) {
			return c.acknowledge(r)
		}
		return err
	}
	if err := c.flushReservation(from, r.Digest); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// Another writer renamed the reservation into blobs/.
			return c.acknowledge(r)
		}
		return err
	}
	// The read-only mark goes on before the name, so a committed blob is never
	// writable under its digest. A filesystem without the mark still commits.
	_ = markReadOnly(from)
	// Rename, so a reader either sees no blob or a whole one. It must never see
	// a partial file under a name that claims a digest.
	to := c.blob(hex)
	// A blob already under the name was committed before; this rename
	// replaces it with the same bytes.
	_, statErr := os.Lstat(to)
	replaced := statErr == nil
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return errors.Join(statErr, c.reopen(from))
	}
	err := os.Rename(from, to)
	if err != nil && reservationGone(from) {
		// Another writer renamed the reservation first; its blob is this
		// commit's outcome.
		return c.acknowledge(r)
	}
	if err != nil && replaced {
		// Windows refuses to replace a read-only blob already under the name.
		// layout.Replace takes the name past the mark and leaves the mark on
		// the replaced file's other names, such as a result linked into an
		// app's folder.
		err = layout.Replace(from, to)
	}
	if err != nil {
		if reservationGone(from) {
			return c.acknowledge(r)
		}
		if replaced {
			// A reader or scanner holds the committed blob, so it cannot be
			// replaced. A blob still under the name with the reservation's
			// size is this commit's outcome once its directory is flushed,
			// and the reservation goes after that. Any other state keeps the
			// reservation, the only whole copy, and answers unavailable.
			kept, found := c.Find(r.Digest)
			own, ownErr := os.Lstat(from)
			if !found || ownErr != nil || kept.Size != own.Size() {
				log.Printf("storage: %s: the reservation stays: the blob it could not replace is gone or of another size: %v", r.Digest, err)
				return errors.Join(fmt.Errorf("%w: replacing the blob of %s: %v", ErrUnavailable, r.Digest, err), c.reopen(from))
			}
			if ackErr := c.acknowledge(r); ackErr != nil {
				return errors.Join(ackErr, c.reopen(from))
			}
			log.Printf("storage: %s: kept the committed blob it could not replace: %v", r.Digest, err)
			_ = clearReadOnly(from)
			if removeErr := os.Remove(from); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				log.Printf("storage: %s: the reservation stays beside its committed blob: %v", r.Digest, removeErr)
			}
			return nil
		}
		// The writer may deliver into the reservation again.
		return errors.Join(err, c.reopen(from))
	}
	// The directory flush makes the new name survive a power cut. From the
	// rename on, the name is visible to every writer, and one of them may
	// report it committed after its own flush; a failed flush here keeps it.
	if err := syncDir(filepath.Dir(to)); err != nil {
		return fmt.Errorf("%w: flushing the blobs directory for %s: %v", ErrUnavailable, r.Digest, err)
	}
	return nil
}

// acknowledge answers a commit whose reservation is gone. Already committed is
// success: a second acknowledgement of the same delivery must not be an error,
// because the process doing the acknowledging may have restarted. A blob an
// earlier version committed gets its read-only mark here. The flush makes sure
// a name another writer created survives a power cut before this writer
// reports it committed.
func (c *ContentStore) acknowledge(r Ref) error {
	if _, ok := c.Find(r.Digest); !ok {
		return fmt.Errorf("%w: nothing was placed for %s", ErrNotFound, r.Digest)
	}
	blob := c.blob(hexOf(r.Digest))
	_ = markReadOnly(blob)
	if err := syncDir(filepath.Dir(blob)); err != nil {
		return fmt.Errorf("%w: flushing the blobs directory for %s: %v", ErrUnavailable, r.Digest, err)
	}
	return nil
}

// flushReservation makes the delivered bytes reach the disk before their name
// does. A read-only reservation this writer cannot open was flushed by the
// writer that marked it. Any other reservation this writer cannot open stays
// for the writer that can, and the commit answers unavailable. A failed flush
// leaves bytes of unknown durability; they are discarded and the commit
// answers unavailable, so the writer delivers them again. A reservation
// another writer flushed and marked meanwhile stays for that writer. An error
// matching os.ErrNotExist means another writer renamed the reservation.
func (c *ContentStore) flushReservation(from, digest string) error {
	f, err := openReservation(from)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return os.ErrNotExist
		}
		// Another writer marks the reservation read-only before it renames
		// it, so the mark is looked at first: a writer that renames between
		// the two looks is seen by the second.
		if readOnly(from) {
			return nil
		}
		if reservationGone(from) {
			return os.ErrNotExist
		}
		log.Printf("storage: %s: the reservation stays for its writer: opening it to flush it: %v", digest, err)
		return fmt.Errorf("%w: opening %s to flush it: %v", ErrUnavailable, digest, err)
	}
	err = syncFile(f)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		return nil
	}
	if reservationGone(from) {
		return os.ErrNotExist
	}
	flushErr := fmt.Errorf("%w: flushing %s: %v", ErrUnavailable, digest, err)
	if readOnly(from) {
		return flushErr
	}
	if removeErr := os.Remove(from); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return errors.Join(flushErr, fmt.Errorf("removing the unflushed reservation: %w", removeErr))
	}
	return flushErr
}

// reservationGone reports whether another writer has renamed the reservation.
func reservationGone(from string) bool {
	_, err := statReservation(from)
	return errors.Is(err, os.ErrNotExist)
}

// reopen clears the read-only mark of a reservation whose commit failed, so
// its writer may deliver into it again.
func (c *ContentStore) reopen(from string) error {
	if err := clearReadOnly(from); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reopening the reservation: %w", err)
	}
	return nil
}

// syncFile and syncDir are the flush points of Commit; tests replace them to
// inject a failure.
var (
	syncFile = (*os.File).Sync
	syncDir  = cas.SyncDir
)

// Remove deletes the committed bytes of digest. Content already absent is
// success, so a collector that crashed after removing can repeat itself. A
// reservation under incoming/ is left to its writer.
func (c *ContentStore) Remove(digest string) error {
	hex := hexOf(digest)
	if hex == "" {
		return fmt.Errorf("%w: cannot remove without a digest", ErrNotFound)
	}
	// layout.Unlink deletes this name past the read-only mark Commit set
	// and leaves the mark on the blob's other names, such as a result linked
	// into an app's folder.
	if err := layout.Unlink(c.blob(hex)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (c *ContentStore) Path(r Ref) string { return Locator(r) }

// Root is where this store keeps its bytes. For the binding and for diagnostics.
func (c *ContentStore) Root() string { return c.root }
