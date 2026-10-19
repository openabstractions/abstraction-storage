//go:build windows

package modelfiles

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"sync"

	"golang.org/x/sys/windows"
)

// FillAdmitted places an admitted object's bytes in a new section through
// decode and seals it, with no hash on the way (INF-MS10). The object was
// admitted once, off the load path, and spans are the admitted index's span
// digests. When r holds OA's record of the object, spans must equal it
// (ErrDigest). When it holds none, the admission was vouched for and no
// byte was hashed yet: the section's first Prove then hashes the whole
// object against digest as well and writes the record once it matches.
// decode is given spans and fills the view as for FillDecoded; a finish it
// returns still completes every block, with nothing hashed. The section is
// lent at once and reports Proven false until Prove has passed. Spans of
// the wrong form, a decoder's error and a cancelled ctx free the section.
// release, when not nil, is called exactly once: when the section is freed,
// or before FillAdmitted returns an error.
func (r *SpanRecords) FillAdmitted(ctx context.Context, src Extent, digest string, spans []string, decode Decoder, release func()) (_ *Section, err error) {
	s := &Section{src: src, digest: digest, release: release}
	defer func() {
		if err != nil {
			s.free()
		}
	}()
	if r == nil {
		return nil, errors.New("modelfiles: an admitted fill needs OA's span records")
	}
	if !filepath.IsAbs(src.Path) || src.Method != zip.Store || src.Offset < 0 || src.Packed <= 0 || src.Length <= 0 {
		return nil, fmt.Errorf("%w: a decoded source is a STORED region of an absolute path", ErrSource)
	}
	if err := (SpanRecord{Digest: digest, Length: src.Length, Spans: spans}).check(); err != nil {
		return nil, err
	}
	if err := checkRange(src); err != nil {
		return nil, err
	}
	rec, recorded := r.Lookup(digest)
	if recorded && (rec.Length != src.Length || !slices.Equal(rec.Spans, spans)) {
		return nil, fmt.Errorf("%w: the admitted spans of %s differ from OA's record", ErrDigest, digest)
	}
	addr, view, err := s.create(src.Length)
	if err != nil {
		return nil, err
	}
	object := view[:src.Length]
	finish, err := decode(ctx, object, spans)
	if err == nil {
		err = ctx.Err()
	}
	if err == nil && finish != nil {
		walkSpans(object, finish, false)
	}
	err = errors.Join(err, windows.UnmapViewOfFile(addr))
	if err != nil {
		return nil, err
	}
	if err := s.seal(); err != nil {
		return nil, err
	}
	s.chunks = slices.Clone(spans)
	if !recorded {
		s.records = r
	}
	s.unproven.Store(true)
	return s, nil
}

// Proven reports whether every span of the section's bytes has been hashed
// against OA's record: at its fill, or by Prove after an admitted fill. A
// damaged section is not proven.
func (s *Section) Proven() bool { return !s.unproven.Load() && !s.Damaged() }

// Damaged reports that Prove found bytes other than the object's. A
// damaged section lends nothing more (ErrDamaged); its owner fills the
// object again and closes this one.
func (s *Section) Damaged() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.damaged
}

// Prove hashes every span of a section FillAdmitted filled against its
// admitted spans, one span at a time through a read-only view of its own,
// checking ctx between spans, so it can run at idle priority after the
// section is lent (INF-MS10). A section filled with no record of its object
// is also hashed whole against its digest, and the record is written once
// it matches. A proven section answers nil at once. Bytes of another digest
// mark the section damaged and are ErrDigest; a damaged section answers
// ErrDamaged after that, and a freed one ErrReleased. Prove holds the
// section as a loan does: a release due meanwhile runs when Prove ends.
func (s *Section) Prove(ctx context.Context) error {
	s.proveMu.Lock()
	defer s.proveMu.Unlock()
	if !s.unproven.Load() {
		return nil
	}
	s.mu.Lock()
	if s.damaged {
		s.mu.Unlock()
		return ErrDamaged
	}
	if s.h == 0 {
		s.mu.Unlock()
		return ErrReleased
	}
	s.active++
	h := s.h
	s.mu.Unlock()
	defer s.endProof()
	addr, err := windows.MapViewOfFile(h, windows.FILE_MAP_READ, 0, 0, uintptr(s.src.Length))
	if err != nil {
		return fmt.Errorf("modelfiles: MapViewOfFile: %w", err)
	}
	//unchecked: unmapping this call's own read-only view
	defer windows.UnmapViewOfFile(addr)
	view := viewBytes(addr, s.src.Length)
	whole := sha256.New()
	damaged := func(why string) error {
		s.mu.Lock()
		s.damaged = true
		s.mu.Unlock()
		return fmt.Errorf("%w: %s of %s; the section is damaged", ErrDigest, why, s.digest)
	}
	for i, want := range s.chunks {
		if err := ctx.Err(); err != nil {
			return err
		}
		span := view[int64(i)*ChunkSize : min(int64(i+1)*ChunkSize, s.src.Length)]
		if sum(span) != want {
			return damaged(fmt.Sprintf("span %d differs from the admitted spans", i))
		}
		if s.records != nil {
			whole.Write(span)
		}
	}
	if s.records != nil {
		if got := "sha256:" + hex.EncodeToString(whole.Sum(nil)); got != s.digest {
			return damaged("the bytes hash to " + got)
		}
		if err := s.records.Put(SpanRecord{Digest: s.digest, Length: s.src.Length, Spans: s.chunks}); err != nil {
			s.recordErr = fmt.Errorf("%w: %s: %v", ErrRecord, s.digest, err)
			log.Printf("%v; the section is proven, and the next fill of this object hashes it whole again", s.recordErr)
		}
	}
	s.unproven.Store(false)
	return nil
}

// endProof ends Prove's hold. The section is freed here when no loan or
// proof holds it and its owner has closed it, or a loan of it has ended
// meanwhile (INF-MS5).
func (s *Section) endProof() {
	s.mu.Lock()
	s.active--
	idle := s.active == 0 && (s.closed || s.loanEnded)
	var h windows.Handle
	if idle {
		h = s.takeLocked()
	}
	s.mu.Unlock()
	if idle {
		s.finish(h)
	}
}

// Hold keeps the section from being freed until the returned function runs,
// as a loan does: an owner's close or a last loan's end meanwhile frees it
// then (INF-MS5). A caller takes it before it lends the section, so a proof
// it runs after the loan finds the section even when the engine has
// released it already. A freed section answers ErrReleased.
func (s *Section) Hold() (func(), error) {
	s.mu.Lock()
	if s.h == 0 {
		s.mu.Unlock()
		return nil, ErrReleased
	}
	s.active++
	s.mu.Unlock()
	var once sync.Once
	return func() { once.Do(s.endProof) }, nil
}
