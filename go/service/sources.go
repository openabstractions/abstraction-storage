package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"

	identity "github.com/openabstractions/abstraction-identity"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
)

// Source is a profile's own stored object, read at any offset.
type Source interface {
	io.ReaderAt
	Size() int64
	Close() error
}

// SourceFor opens, for peer, an object a profile keeps outside the store;
// nil reads as not found. The read policy has already permitted the digest.
type SourceFor func(ctx context.Context, peer *identity.Peer, digest string) Source

// PresentFor reports whether peer keeps an object of digest under a profile
// that keeps its own objects, and whether peer may keep such objects at all.
type PresentFor func(ctx context.Context, peer *identity.Peer, digest string) (present, admitted bool)

// EnableSources lets a request input profile serve its own objects through
// content-reader@1 and answer Missing for them. Configure it before Serve.
func (h *Component) EnableSources(sources SourceFor, present PresentFor) error {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()
	if h.serving || h.ctx.Err() != nil || h.registry.sources != nil || sources == nil || present == nil {
		return errors.New("storage: configure sources once, before Serve")
	}
	h.registry.sources, h.registry.present = sources, present
	return nil
}

// openSource opens a profile's own object for an Open the store missed.
func (c receiver) openSource(digest string) (api.OpenResult, error) {
	r := c.registry
	src := r.sources(c.ctx, c.peer, digest)
	if src == nil {
		return api.OpenResult{Outcome: api.OpenOutcomeNotFound}, nil
	}
	var nonce [24]byte
	if _, e := rand.Read(nonce[:]); e != nil || c.ctx.Err() != nil {
		//unchecked: an unregistered source is released; its close error has no reader
		src.Close()
		return api.OpenResult{Outcome: api.OpenOutcomeUnavailable}, nil
	}
	handle := hex.EncodeToString(nonce[:])
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		//unchecked: an unregistered source is released; its close error has no reader
		src.Close()
		return api.OpenResult{Outcome: api.OpenOutcomeUnavailable}, nil
	}
	r.resources[handle] = &resource{src: src, digest: digest, scope: c.scope, expires: r.now().Add(IdleLifetime)}
	r.expiry.note(IdleLifetime)
	return api.OpenResult{Outcome: api.OpenOutcomeOpened, Resource: &api.Resource{Handle: handle, Digest: digest, Size: src.Size(), Verification: api.VerificationUnverified}}, nil
}

// readSource reads one chunk of a profile's own object; the caller holds v.mu.
func (c receiver) readSource(v *resource, offset, maxBytes int64) (api.ReadResult, error) {
	total := v.src.Size()
	if offset > total {
		return api.ReadResult{Outcome: api.ReadOutcomeInvalid}, nil
	}
	n := min(maxBytes, total-offset)
	data := make([]byte, int(n))
	if read, e := v.src.ReadAt(data, offset); int64(read) != n && e != nil {
		return api.ReadResult{Outcome: api.ReadOutcomeUnavailable}, nil
	}
	if c.ctx.Err() != nil {
		return api.ReadResult{Outcome: api.ReadOutcomeUnavailable}, nil
	}
	return api.ReadResult{Outcome: api.ReadOutcomeData, Chunk: &api.Chunk{Offset: offset, Total: total, Data: data, EOF: offset+n == total}}, nil
}
