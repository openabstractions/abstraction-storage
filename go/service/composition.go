package service

import (
	"context"
	"errors"
	"io"

	identity "github.com/openabstractions/abstraction-identity"
	storage "github.com/openabstractions/abstraction-storage/go"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
)

// ReadAuthorized composes bounded content access inside a service. authorize
// must decide for the original bound caller; it is called before lookup and on
// each chunk, using the same refusal and file-change checks as the IPC reader.
// Returned bytes remain unverified: the consumer must verify their digest.
func ReadAuthorized(ctx context.Context, store storage.Store, authorize func(context.Context, string) error, digest string, limit int64) ([]byte, string) {
	return ReadAuthorizedCharged(ctx, store, authorize, digest, limit, nil)
}

// ReadAuthorizedCharged is ReadAuthorized that names the object's stored size
// to charge once the read is authorized and before a byte is read; a nil
// charge charges nothing. When charge fails nothing is read and the status is
// "unavailable"; the charge knows why. The bytes read never pass the size
// charged.
func ReadAuthorizedCharged(ctx context.Context, store storage.Store, authorize func(context.Context, string) error, digest string, limit int64, charge func(size int64) error) ([]byte, string) {
	if store == nil || authorize == nil || limit < 1 {
		return nil, "unavailable"
	}
	r := newRegistry(store, func(ctx context.Context, _ *identity.Peer, d string) error { return authorize(ctx, d) })
	defer r.close()
	c := receiver{registry: r, scope: "composed-call", ctx: ctx}
	opened, err := c.Open(digest)
	if err != nil {
		return nil, "unavailable"
	}
	if opened.Outcome != api.OpenOutcomeOpened {
		return nil, opened.Outcome.String()
	}
	if opened.Resource.Size > limit {
		return nil, "too_large"
	}
	var data []byte
	if charge != nil {
		if charge(opened.Resource.Size) != nil {
			return nil, "unavailable"
		}
		limit = opened.Resource.Size
		data = make([]byte, 0, limit)
	}
	for {
		page, err := c.Read(opened.Resource.Handle, int64(len(data)), 65536)
		if err != nil {
			return nil, "unavailable"
		}
		if page.Outcome != api.ReadOutcomeData {
			return nil, page.Outcome.String()
		}
		if page.Chunk == nil || int64(len(data))+int64(len(page.Chunk.Data)) > limit {
			return nil, "too_large"
		}
		data = append(data, page.Chunk.Data...)
		if page.Chunk.EOF {
			return data, "read"
		}
		if len(page.Chunk.Data) == 0 {
			return nil, "unavailable"
		}
	}
}

// OpenAuthorized is ReadAuthorized as a stream: the bytes arrive a read step
// at a time, each step authorized as ReadAuthorized authorizes its chunks, and
// nothing bounds the size. The status is ReadAuthorized's; with "read" the
// caller reads and closes the stream and verifies the digest itself.
func OpenAuthorized(ctx context.Context, store storage.Store, authorize func(context.Context, string) error, digest string) (io.ReadCloser, string) {
	if store == nil || authorize == nil {
		return nil, "unavailable"
	}
	r := newRegistry(store, func(ctx context.Context, _ *identity.Peer, d string) error { return authorize(ctx, d) })
	c := receiver{registry: r, scope: "composed-call", ctx: ctx}
	opened, err := c.Open(digest)
	if err != nil {
		r.close()
		return nil, "unavailable"
	}
	if opened.Outcome != api.OpenOutcomeOpened {
		r.close()
		return nil, opened.Outcome.String()
	}
	return &authorizedStream{registry: r, c: c, handle: opened.Resource.Handle, size: opened.Resource.Size}, "read"
}

// authorizedStream pages one opened resource through its receiver.
type authorizedStream struct {
	registry *registry
	c        receiver
	handle   string
	// size is the opened object's stored size.
	size    int64
	offset  int64
	pending []byte
	done    bool
}

func (s *authorizedStream) Read(p []byte) (int, error) {
	for len(s.pending) == 0 {
		if s.done {
			return 0, io.EOF
		}
		page, err := s.c.Read(s.handle, s.offset, 65536)
		if err != nil {
			return 0, err
		}
		if page.Outcome != api.ReadOutcomeData || page.Chunk == nil {
			return 0, errors.New("storage: read " + page.Outcome.String())
		}
		if len(page.Chunk.Data) == 0 && !page.Chunk.EOF {
			return 0, errors.New("storage: read made no progress")
		}
		s.pending, s.done = page.Chunk.Data, page.Chunk.EOF
		s.offset += int64(len(page.Chunk.Data))
	}
	n := copy(p, s.pending)
	s.pending = s.pending[n:]
	return n, nil
}

// Size is the opened object's stored size, which a caller that sends it on
// states as its length.
func (s *authorizedStream) Size() int64 { return s.size }

func (s *authorizedStream) Close() error {
	s.registry.close()
	return nil
}
