// Package blob puts bytes into a content-addressed store under their digest.
//
// Put is the one writer sequence for a caller that holds the bytes itself.
// It writes into a reservation of its own and discards only that reservation
// on failure (STO-W17). Through a store that offers only Place it creates the
// shared location exclusively and leaves it for the store's own recovery on
// failure (STO-W18). It hashes and counts the bytes on the way through and
// commits only bytes that match the digest and size (STO-W5).
package blob

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"

	cas "github.com/openabstractions/abstraction-cas/go"
	storage "github.com/openabstractions/abstraction-storage/go"
	digestfmt "github.com/openabstractions/abstraction-storage/go/digest"
)

// Put stores size bytes under digest in store and returns the
// committed Ref. write receives a writer that accepts at most size bytes.
func Put(ctx context.Context, store storage.Store, digest string, size int64,
	write func(io.Writer) error) (storage.Ref, error) {
	local, isLocal := store.(storage.Local)
	writable, isWritable := store.(storage.Writable)
	if !isLocal || !isWritable {
		return storage.Ref{}, storage.ErrReadOnly
	}
	if found, ok := store.Find(digest); ok {
		return flushed(local, found)
	}
	reserving, ok := store.(storage.Reserving)
	if !ok {
		ref, err := store.Place(digest, size)
		if err != nil {
			return storage.Ref{}, err
		}
		if found, ok := store.Find(digest); ok && local.Path(found) == local.Path(ref) {
			return flushed(local, found)
		}
		// The location is created exclusively and never truncated or
		// removed: on a failure it stays for the store's own recovery.
		f, err := os.OpenFile(local.Path(ref), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return storage.Ref{}, err
		}
		if err := commit(ctx, writable, ref, f, size, write); err != nil {
			return storage.Ref{}, err
		}
		return committed(store, ref)
	}
	ref, err := reserving.Reserve(digest, size)
	if err != nil {
		return storage.Ref{}, err
	}
	if found, ok := store.Find(digest); ok && local.Path(found) == local.Path(ref) {
		// Reserve answered the committed blob.
		return flushed(local, found)
	}
	f, err := os.OpenFile(local.Path(ref), os.O_WRONLY, 0)
	if err == nil {
		err = commit(ctx, writable, ref, f, size, write)
	}
	if err != nil {
		return storage.Ref{}, errors.Join(err, reserving.Discard(ref))
	}
	return committed(store, ref)
}

// flushed reports a committed blob after its folder is flushed: a commit
// whose folder flush failed leaves its blob findable.
func flushed(local storage.Local, found storage.Ref) (storage.Ref, error) {
	if err := cas.SyncDir(filepath.Dir(local.Path(found))); err != nil {
		return storage.Ref{}, err
	}
	return found, nil
}

// commit fills the new empty file f through write, closes it, and commits
// ref when the bytes match its digest and size.
func commit(ctx context.Context, writable storage.Writable, ref storage.Ref, f *os.File,
	size int64, write func(io.Writer) error) error {
	if err := errors.Join(fill(ctx, f, ref.Digest, size, write), f.Close()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return writable.Commit(ref)
}

// committed answers the blob a successful commit of ref published.
func committed(store storage.Store, ref storage.Ref) (storage.Ref, error) {
	if found, ok := store.Find(ref.Digest); ok {
		return found, nil
	}
	return storage.Ref{}, fmt.Errorf("%w: %s is not findable after its commit", storage.ErrUnavailable, ref.Digest)
}

// fill writes the bytes into f, refusing a file that is not a new empty one,
// and checks their count and SHA-256.
func fill(ctx context.Context, f *os.File, digest string, size int64, write func(io.Writer) error) error {
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() != 0 {
		return errors.Join(fmt.Errorf("blob: the reservation of %s is not a new empty file", digest), err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	w := &sizedWriter{to: f, sum: sha256.New(), left: size}
	if err := write(w); err != nil {
		return err
	}
	switch {
	case w.over:
		return fmt.Errorf("blob: more than the declared %d bytes of %s", size, digest)
	case w.left != 0:
		return fmt.Errorf("blob: %d of the declared %d bytes of %s", size-w.left, size, digest)
	case digestfmt.Hex(w.sum.Sum(nil)) != digest:
		return fmt.Errorf("blob: the bytes do not hash to %s", digest)
	}
	return nil
}

// sizedWriter passes at most left bytes to to and hashes what passes.
type sizedWriter struct {
	to   io.Writer
	sum  hash.Hash
	left int64
	over bool
}

func (w *sizedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.left {
		w.over = true
		return 0, errors.New("blob: bytes beyond the declared size")
	}
	n, err := w.to.Write(p)
	w.sum.Write(p[:n])
	w.left -= int64(n)
	return n, err
}
