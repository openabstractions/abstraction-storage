package storage

import (
	"fmt"
	"os"
	"path/filepath"
)

// ForeignStore is somebody else's content-addressed store, read and never
// written.
//
// This is the half that pays for the design. Once a registry has told us an
// artifact's digest, finding out whether those exact bytes are already on this
// disk is a stat rather than a download — and it does not require hashing 116 GB
// either, because these stores already name their files by content:
//
//	a manifest store  blobs/sha256-<hex>     named by digest
//	HuggingFace       blobs/<etag>           the etag IS the sha256, for LFS
//	an engine host    reads the HuggingFace layout
//
// Read-only, deliberately. Their layouts are theirs to change, and a tool that
// writes into another tool's cache is a tool that breaks when the other one
// upgrades. Place returns ErrReadOnly.
//
// A store that names files by filename only is absent on purpose, and it is the
// argument in miniature: one was the largest store on the machine that was measured, 44 GB, and it publishes no
// digest — so nothing can tell whether its bytes are the same as anyone else's.
// That is not a limitation of this code.
type ForeignStore struct {
	name string
	// dir holds content-named files.
	dir string
	// prefix is what the store puts before the hex digest, if anything. A manifest
	// store writes "sha256-"; HuggingFace writes nothing.
	prefix string
}

func NewForeignStore(name, dir, prefix string) *ForeignStore {
	return &ForeignStore{name: name, dir: dir, prefix: prefix}
}

func (f *ForeignStore) Name() string { return f.name }

func (f *ForeignStore) Find(digest string) (Ref, bool) {
	hex := hexOf(digest)
	if hex == "" {
		return Ref{}, false
	}
	p := filepath.Join(f.dir, f.prefix+hex)
	st, err := os.Stat(p)
	if err != nil || st.IsDir() {
		return Ref{}, false
	}
	return NewRef(f.name, digest, p, st.Size()), true
}

func (f *ForeignStore) Place(string, int64) (Ref, error) {
	return Ref{}, fmt.Errorf("%w: %s", ErrReadOnly, f.name)
}

func (f *ForeignStore) Path(r Ref) string { return Locator(r) }

// hexOf returns the hex part of a digest in the grammar ValidDigest accepts,
// or empty for any other form, before any path is built from it.
func hexOf(digest string) string {
	if !ValidDigest(digest) {
		return ""
	}
	return digest[7:]
}
