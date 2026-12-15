package storage

import (
	"crypto/rand"
	"crypto/sha256"
	hexenc "encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Reservations of their own (STO-W17, STO-W18):
//
//	<root>/incoming/sha256-<hex>.<token>         one writer's reservation
//	<root>/incoming/sha256-<hex>.<token>.owner   the writer that owns it
//
// The token is 128 random bits in hex. The owner record is created before
// the reservation and removed after it, so a reservation always has one
// unless a power cut lost it.

// reservation is the path of one writer's reservation.
func (c *ContentStore) reservation(hex, token string) string {
	return filepath.Join(c.root, "incoming", "sha256-"+hex+"."+token)
}

// parseIncoming reads an incoming entry's name: a shared reservation
// (sha256-<hex>), a writer's own (sha256-<hex>.<token>) or its owner record.
func parseIncoming(name string) (digestHex, token string, ownerRecord, ok bool) {
	rest, found := strings.CutPrefix(name, "sha256-")
	if !found || len(rest) < 64 || !lowerHex(rest[:64]) {
		return "", "", false, false
	}
	digestHex, rest = rest[:64], rest[64:]
	if rest == "" {
		return digestHex, "", false, true
	}
	rest, ownerRecord = strings.CutSuffix(rest, ownerSuffix)
	if len(rest) != 33 || rest[0] != '.' || !lowerHex(rest[1:]) {
		return "", "", false, false
	}
	return digestHex, rest[1:], ownerRecord, true
}

func lowerHex(s string) bool {
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// reserved answers the reservation path a Ref from Reserve names, and false
// for any other Ref: a placed or committed one, or another store's.
func (c *ContentStore) reserved(r Ref) (string, bool) {
	digestHex := hexOf(r.Digest)
	path := Locator(r)
	if digestHex == "" || path == "" || filepath.Clean(filepath.Dir(path)) != filepath.Clean(filepath.Join(c.root, "incoming")) {
		return "", false
	}
	h, token, ownerRecord, ok := parseIncoming(filepath.Base(path))
	if !ok || h != digestHex || token == "" || ownerRecord {
		return "", false
	}
	return path, true
}

func newToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hexenc.EncodeToString(b[:]), nil
}

// Reserve creates a reservation for this writer alone. It first recovers the
// digest's reservations whose writers stopped. When the digest is already
// committed it returns the blob's Ref, as Place does.
func (c *ContentStore) Reserve(digest string, size int64) (Ref, error) {
	digestHex := hexOf(digest)
	if digestHex == "" {
		return Ref{}, fmt.Errorf("%w: a content-addressed store needs a digest to reserve by", ErrNotFound)
	}
	if size < 0 {
		return Ref{}, fmt.Errorf("storage: a reservation of %s needs a size of zero or more", digest)
	}
	if r, ok := c.Find(digest); ok {
		return r, nil
	}
	c.reclaim(digestHex, size, time.Now())
	if r, ok := c.Find(digest); ok {
		return r, nil
	}
	path, err := c.create(digestHex, size)
	if err != nil {
		return Ref{}, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return Ref{}, errors.Join(fmt.Errorf("%w: reserving %s: %v", ErrUnavailable, digest, err), removeIfPresent(path+ownerSuffix))
	}
	if err := f.Close(); err != nil {
		return Ref{}, errors.Join(fmt.Errorf("%w: reserving %s: %v", ErrUnavailable, digest, err), removeIfPresent(path), removeIfPresent(path+ownerSuffix))
	}
	return NewRef(c.name, digest, path, size), nil
}

// create writes the owner record of a new reservation and answers the
// reservation's path. The reservation itself does not exist yet.
func (c *ContentStore) create(digestHex string, size int64) (string, error) {
	token, err := newToken()
	if err != nil {
		return "", fmt.Errorf("%w: naming a reservation: %v", ErrUnavailable, err)
	}
	path := c.reservation(digestHex, token)
	if err := writeOwner(path+ownerSuffix, currentOwner(size)); err != nil {
		return "", fmt.Errorf("%w: recording the owner of a reservation of sha256:%s: %v", ErrUnavailable, digestHex, err)
	}
	return path, nil
}

// Discard removes exactly the reservation the Ref names, then its owner
// record. A Ref that names no reservation of this store, such as a committed
// blob's, is left alone.
func (c *ContentStore) Discard(r Ref) error {
	path, ok := c.reserved(r)
	if !ok {
		return nil
	}
	return c.discard(path)
}

func (c *ContentStore) discard(path string) error {
	if err := removeIfPresent(path); err != nil {
		return fmt.Errorf("storage: discarding a reservation: %w", err)
	}
	if err := removeIfPresent(path + ownerSuffix); err != nil {
		return fmt.Errorf("storage: discarding a reservation's owner record: %w", err)
	}
	return nil
}

// dropLate removes the reservation of a writer whose digest is already
// committed. What another reader holds open stays, with a log line, and goes
// with the next recovery: the bytes are kept either way.
func (c *ContentStore) dropLate(r Ref, from string) {
	if err := c.discard(from); err != nil {
		log.Printf("storage: %s: a late reservation of committed sha256:%s stays: %v", c.name, hexOf(r.Digest), err)
	}
}

// commitReserved publishes one writer's reservation under its digest. It
// acts on that reservation alone. When the blob already exists it discards
// the reservation and acknowledges the blob.
func (c *ContentStore) commitReserved(r Ref, from string) error {
	if _, err := os.Lstat(from); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// An earlier Commit of this Ref published it, or recovery removed
			// it as a stopped writer's; acknowledge tells the two apart.
			return c.acknowledge(r)
		}
		return fmt.Errorf("%w: reading the reservation of %s: %v", ErrUnavailable, r.Digest, err)
	}
	if _, ok := c.Find(r.Digest); ok {
		c.dropLate(r, from)
		return c.acknowledge(r)
	}
	if err := flushOwn(from); err != nil {
		return fmt.Errorf("%w: flushing %s: %v", ErrUnavailable, r.Digest, err)
	}
	// The read-only mark goes on before the name, so a committed blob is never
	// writable under its digest. A filesystem without the mark still commits.
	_ = markReadOnly(from)
	to := c.blob(hexOf(r.Digest))
	// The rename refuses an existing blob, so another writer's committed
	// blob keeps its bytes and its identity.
	if err := publishExclusive(from, to); err != nil {
		if _, ok := c.Find(r.Digest); ok || errors.Is(err, fs.ErrExist) {
			// Another writer committed the digest first.
			c.dropLate(r, from)
			return c.acknowledge(r)
		}
		if reservationGone(from) {
			return fmt.Errorf("%w: the reservation of %s is gone", ErrUnavailable, r.Digest)
		}
		return errors.Join(fmt.Errorf("%w: publishing %s: %v", ErrUnavailable, r.Digest, err), c.reopen(from))
	}
	if err := removeIfPresent(from + ownerSuffix); err != nil {
		log.Printf("storage: %s: the owner record of committed sha256:%s stays: %v", c.name, hexOf(r.Digest), err)
	}
	// The directory flush makes the new name survive a power cut.
	if err := syncDir(filepath.Dir(to)); err != nil {
		return fmt.Errorf("%w: flushing the blobs directory for %s: %v", ErrUnavailable, r.Digest, err)
	}
	return nil
}

// flushOwn makes a writer's own delivered bytes reach the disk.
func flushOwn(path string) error {
	f, err := openReservation(path)
	if err != nil {
		return err
	}
	err = syncFile(f)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// reclaim recovers the reservations of digestHex whose writers stopped,
// before a new writer reserves it (STO-W18). A stopped writer's reservation
// of the declared size, or of any size when the size is unknown, is hashed
// and published when it matches; any other is removed with its owner record.
// A shared reservation is never truncated or completed unseen: a read-only
// one of that size is hashed the same way, and a writable one belongs to a
// live Place writer and stays.
func (c *ContentStore) reclaim(digestHex string, size int64, now time.Time) {
	dir := filepath.Join(c.root, "incoming")
	entries, err := os.ReadDir(dir)
	if err != nil {
		log.Printf("storage: %s: listing reservations of sha256:%s: %v", c.name, digestHex, err)
		return
	}
	published := false
	for _, entry := range entries {
		h, token, ownerRecord, ok := parseIncoming(entry.Name())
		if !ok || h != digestHex {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		switch {
		case token == "":
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsRegular() || !readOnly(path) || size > 0 && info.Size() != size {
				continue
			}
			published = c.adopt(digestHex, path, size, published, "a read-only shared reservation") || published
		case ownerRecord:
			c.removeOrphanOwner(digestHex, path, now)
		default:
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsRegular() || !stopped(path, now) {
				continue
			}
			if published {
				c.removeRecovered(digestHex, path, "a stopped writer's reservation of a published digest")
				continue
			}
			if info.Size() == 0 || size > 0 && info.Size() != size {
				c.removeRecovered(digestHex, path, "a stopped writer's partial reservation")
				continue
			}
			published = c.adopt(digestHex, path, size, published, "a stopped writer's reservation") || published
		}
	}
}

// adopt takes a recovered reservation under a new name this process owns, so
// no other writer or recovery acts on it meanwhile, then hashes it. Bytes that
// match the digest are published; any others are removed. It reports whether
// the digest was published.
func (c *ContentStore) adopt(digestHex, path string, size int64, published bool, cause string) bool {
	own, err := c.create(digestHex, size)
	if err != nil {
		log.Printf("storage: %s: sha256:%s: recovering %s: %v", c.name, digestHex, cause, err)
		return false
	}
	if err := os.Rename(path, own); err != nil {
		// Another recovery took it, or its writer still holds it open.
		_ = removeIfPresent(own + ownerSuffix)
		return false
	}
	// A shared reservation's writer marked it after its flush; this commit
	// flushes and marks it again as its own.
	_ = clearReadOnly(own)
	if err := removeIfPresent(path + ownerSuffix); err != nil {
		log.Printf("storage: %s: the owner record of recovered sha256:%s stays: %v", c.name, digestHex, err)
	}
	if published {
		c.removeRecovered(digestHex, own, cause+" after the digest was published")
		return false
	}
	sum, err := hashFile(own)
	if err != nil || sum != digestHex {
		reason := "its bytes do not match the digest"
		if err != nil {
			reason = "its bytes could not be read: " + err.Error()
		}
		c.removeRecovered(digestHex, own, cause+": "+reason)
		return false
	}
	if err := c.commitReserved(NewRef(c.name, "sha256:"+digestHex, own, size), own); err != nil {
		log.Printf("storage: %s: sha256:%s: publishing %s: %v", c.name, digestHex, cause, err)
		_ = c.discard(own)
		_, ok := c.Find("sha256:" + digestHex)
		return ok
	}
	log.Printf("storage: %s: sha256:%s: published %s after its bytes matched the digest", c.name, digestHex, cause)
	return true
}

// removeRecovered removes a recovered reservation and its owner record and
// writes the log line naming the digest and the cause.
func (c *ContentStore) removeRecovered(digestHex, path, cause string) {
	if err := c.discard(path); err != nil {
		log.Printf("storage: %s: sha256:%s: removing %s: %v", c.name, digestHex, cause, err)
		return
	}
	log.Printf("storage: %s: sha256:%s: removed %s", c.name, digestHex, cause)
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hexenc.EncodeToString(h.Sum(nil)), nil
}

// sweepStopped removes, at store open, the reservations of stopped writers
// that are not full size and the owner records left without a reservation.
// Full-size ones wait for the next Reserve of their digest, so opening a
// store never hashes them. Shared reservations stay.
func (c *ContentStore) sweepStopped(now time.Time) {
	dir := filepath.Join(c.root, "incoming")
	entries, err := os.ReadDir(dir)
	if err != nil {
		log.Printf("storage: %s: listing reservations: %v", c.name, err)
		return
	}
	for _, entry := range entries {
		digestHex, token, ownerRecord, ok := parseIncoming(entry.Name())
		if !ok || token == "" {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if ownerRecord {
			c.removeOrphanOwner(digestHex, path, now)
			continue
		}
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || !stopped(path, now) {
			continue
		}
		declared := int64(0)
		if o, err := readOwner(path + ownerSuffix); err == nil && o.Size > 0 {
			declared = o.Size
		}
		if info.Size() == 0 || declared > 0 && info.Size() != declared {
			c.removeRecovered(digestHex, path, "a stopped writer's partial reservation")
		}
	}
}

// DiscardStopped removes the reservations of digest whose writers stopped,
// whatever their size, with their owner records. A live writer's reservation
// and Place's shared location stay. A writer's startup reconciliation calls it
// for each unfinished upload (STO-W9).
func (c *ContentStore) DiscardStopped(digest string) error {
	digestHex := hexOf(digest)
	if digestHex == "" {
		return fmt.Errorf("%w: cannot discard without a digest", ErrNotFound)
	}
	dir := filepath.Join(c.root, "incoming")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	now := time.Now()
	for _, entry := range entries {
		h, token, ownerRecord, ok := parseIncoming(entry.Name())
		if !ok || h != digestHex || token == "" {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if ownerRecord {
			c.removeOrphanOwner(digestHex, path, now)
			continue
		}
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && stopped(path, now) {
			c.removeRecovered(digestHex, path, "an unfinished upload's reservation at its writer's startup")
		}
	}
	return nil
}

// removeOrphanOwner removes a stopped writer's owner record whose reservation
// is gone.
func (c *ContentStore) removeOrphanOwner(digestHex, ownerPath string, now time.Time) {
	reservation := strings.TrimSuffix(ownerPath, ownerSuffix)
	if !reservationGone(ownerPath) && reservationGone(reservation) && stopped(reservation, now) {
		c.removeRecovered(digestHex, reservation, "the owner record of a stopped writer without its reservation")
	}
}
