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
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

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
func (r *SpanRecords) FillAdmitted(ctx context.Context, src Extent, digest string, spans []string, decode Decoder, release func()) (*Section, error) {
	return r.fillAdmitted(ctx, src, digest, spans, func(ctx context.Context, view []byte, spans []string, _ *SpanFeed) (func(int) func([]byte), error) {
		return decode(ctx, view, spans)
	}, false, release)
}

// FillAdmittedFed is FillAdmitted for a package never proven on this
// computer: the section's check runs beside the fill. decode tells feed
// each span whose bytes are final as it places them; every span is final
// once the fill's pass over its blocks ends. Hash workers wait on the feed
// and hash each span against spans, and one more hashes the whole object in
// order against digest when r holds no record of it, all through a
// read-only view of the section's own, with no read from disk. The fill
// never waits for them. Check answers their outcome.
func (r *SpanRecords) FillAdmittedFed(ctx context.Context, src Extent, digest string, spans []string, decode FedDecoder, release func()) (*Section, error) {
	return r.fillAdmitted(ctx, src, digest, spans, decode, true, release)
}

// fedOutcome is what the hash workers of a fed fill found.
type fedOutcome struct {
	bad    int
	digest string
	err    error
}

func (r *SpanRecords) fillAdmitted(ctx context.Context, src Extent, digest string, spans []string, decode FedDecoder, fed bool, release func()) (_ *Section, err error) {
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
	var feed *SpanFeed
	var hold chan bool
	if fed {
		raddr, rerr := windows.MapViewOfFile(s.h, windows.FILE_MAP_READ, 0, 0, uintptr(src.Length))
		if rerr != nil {
			//unchecked: unmapping the fill's own writable view on the way out
			windows.UnmapViewOfFile(addr)
			return nil, fmt.Errorf("modelfiles: MapViewOfFile: %w", rerr)
		}
		feed = newSpanFeed(len(spans))
		checkCtx, cancel := context.WithCancel(context.Background())
		hold = make(chan bool, 1)
		s.fedDone = make(chan struct{})
		whole := !recorded
		go func() {
			bad, got, ferr := fedProof(checkCtx, viewBytes(raddr, src.Length), spans, whole, feed)
			cancel()
			//unchecked: unmapping the hash workers' own read-only view
			windows.UnmapViewOfFile(raddr)
			s.fed = fedOutcome{bad: bad, digest: got, err: ferr}
			close(s.fedDone)
			if <-hold {
				s.endProof()
			}
		}()
		defer func() {
			if err != nil {
				cancel()
				hold <- false
				<-s.fedDone
			}
		}()
	}
	finish, err := decode(ctx, object, spans, feed)
	if err == nil {
		err = ctx.Err()
	}
	if err == nil && finish != nil {
		walkSpans(object, finish, false)
	}
	if err == nil {
		feed.all()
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
	if hold != nil {
		// The hash workers hold the section as a proof does until they end.
		s.mu.Lock()
		s.active++
		s.mu.Unlock()
		hold <- true
	}
	return s, nil
}

// fedProof hashes each span of view against want as feed says it is final,
// on several goroutines taking spans in order, and with whole set all of
// view in order on one more, as spreadProof does.
func fedProof(ctx context.Context, view []byte, want []string, whole bool, feed *SpanFeed) (bad int, digest string, err error) {
	var badAt atomic.Int64
	badAt.Store(-1)
	wait := func(i int) bool {
		select {
		case <-feed.ready[i]:
			return ctx.Err() == nil && badAt.Load() < 0
		case <-ctx.Done():
			return false
		}
	}
	var wg sync.WaitGroup
	if whole {
		wg.Go(func() {
			h := sha256.New()
			for i := range want {
				if !wait(i) {
					return
				}
				h.Write(view[i*ChunkSize : min((i+1)*ChunkSize, len(view))])
				if fedHashed != nil {
					fedHashed(true, i)
				}
			}
			digest = "sha256:" + hex.EncodeToString(h.Sum(nil))
		})
	}
	var next atomic.Int64
	for range max(1, min(runtime.GOMAXPROCS(0)-1, len(want))) {
		wg.Go(func() {
			for i := int(next.Add(1) - 1); i < len(want); i = int(next.Add(1) - 1) {
				if !wait(i) {
					return
				}
				if sum(view[i*ChunkSize:min((i+1)*ChunkSize, len(view))]) != want[i] {
					badAt.CompareAndSwap(-1, int64(i))
				}
				if fedHashed != nil {
					fedHashed(false, i)
				}
			}
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return -1, "", err
	}
	return int(badAt.Load()), digest, nil
}

// fedHashed, when a test sets it, hears each span a fed fill's hash workers
// have hashed: by the whole-object hasher when whole is set.
var fedHashed func(whole bool, span int)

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
	return s.prove(ctx, false)
}

// Check is Prove on the section's bytes in memory at the caller's
// priority, with its work spread: the spans are hashed on several
// goroutines, and a section filled with no record of its object is hashed
// whole, in order, on one more at the same time. A package met for the
// first time is checked this way as soon as its fill ends, while the loans
// that read it wait for the outcome; nothing is read from disk again.
func (s *Section) Check(ctx context.Context) error {
	return s.prove(ctx, true)
}

func (s *Section) prove(ctx context.Context, spread bool) error {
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
	var got string
	if s.fedDone != nil {
		select {
		case <-s.fedDone:
		case <-ctx.Done():
			return ctx.Err()
		}
		if s.fed.err != nil {
			return s.fed.err
		}
		if s.fed.bad >= 0 {
			return damaged(fmt.Sprintf("span %d differs from the admitted spans", s.fed.bad))
		}
		got = s.fed.digest
	} else if spread {
		bad, digest, err := spreadProof(ctx, view, s.chunks, s.records != nil)
		if err != nil {
			return err
		}
		if bad >= 0 {
			return damaged(fmt.Sprintf("span %d differs from the admitted spans", bad))
		}
		got = digest
	} else {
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
		got = "sha256:" + hex.EncodeToString(whole.Sum(nil))
	}
	if s.records != nil {
		if got != s.digest {
			return damaged("the bytes hash to " + got)
		}
		if err := s.records.Put(ctx, SpanRecord{Digest: s.digest, Length: s.src.Length, Spans: s.chunks}); err != nil {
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

// spreadProof hashes each ChunkSize span of view against want on several
// goroutines and, with whole set, all of view in order on one more, at the
// same time. bad is the index of a span other than want, -1 when every span
// matches; digest is view's "sha256:" digest when whole is set and no span
// differed.
func spreadProof(ctx context.Context, view []byte, want []string, whole bool) (bad int, digest string, err error) {
	var badAt atomic.Int64
	badAt.Store(-1)
	var wg sync.WaitGroup
	if whole {
		wg.Go(func() {
			h := sha256.New()
			for at := 0; at < len(view); at += ChunkSize {
				if ctx.Err() != nil || badAt.Load() >= 0 {
					return
				}
				h.Write(view[at:min(at+ChunkSize, len(view))])
			}
			digest = "sha256:" + hex.EncodeToString(h.Sum(nil))
		})
	}
	var next atomic.Int64
	for range max(1, min(runtime.GOMAXPROCS(0)-1, len(want))) {
		wg.Go(func() {
			for i := int(next.Add(1) - 1); i < len(want); i = int(next.Add(1) - 1) {
				if ctx.Err() != nil || badAt.Load() >= 0 {
					return
				}
				if sum(view[i*ChunkSize:min((i+1)*ChunkSize, len(view))]) != want[i] {
					badAt.CompareAndSwap(-1, int64(i))
				}
			}
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return -1, "", err
	}
	return int(badAt.Load()), digest, nil
}
