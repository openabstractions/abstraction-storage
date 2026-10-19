// Package client reads explicitly authorized content through one service binding.
package client

import (
	"context"
	"errors"
	"github.com/openabstractions/abstraction-identity/listen"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
	contentdigest "github.com/openabstractions/abstraction-storage/go/digest"
	"time"
)

type Resource = api.Resource
type Client struct{ transport listen.FrameClient }

// NewWithTransport retains the caller's endpoint, server trust and waiting limits.
func NewWithTransport(transport listen.FrameClient) *Client {
	return &Client{transport.WithDefaults(5*time.Second, 1<<20)}
}
func validResource(r Resource) bool {
	return r.Handle != "" && len(r.Handle) <= 128 && r.Size >= 0 && r.Verification == api.VerificationUnverified && contentdigest.Valid(r.Digest)
}
func (c *Client) Open(ctx context.Context, digest string) (api.OpenResult, error) {
	if !contentdigest.Valid(digest) {
		return api.OpenResult{}, errors.New("storage: canonical SHA256 digest required")
	}
	if e := ctx.Err(); e != nil {
		return api.OpenResult{}, e
	}
	r, e := api.NewContentReaderClient(c.transport.WithContext(ctx)).Open(digest)
	if e != nil {
		return api.OpenResult{}, e
	}
	if r.Resource != nil && (!validResource(*r.Resource) || r.Resource.Digest != digest) {
		return api.OpenResult{}, errors.New("storage: inconsistent open result")
	}
	return r, nil
}
func (c *Client) Read(ctx context.Context, resource Resource, offset, maxBytes int64) (api.ReadResult, error) {
	if !validResource(resource) || offset < 0 || offset > resource.Size || maxBytes < 1 || maxBytes > 65536 {
		return api.ReadResult{}, errors.New("storage: invalid read bounds")
	}
	if e := ctx.Err(); e != nil {
		return api.ReadResult{}, e
	}
	r, e := api.NewContentReaderClient(c.transport.WithContext(ctx)).Read(resource.Handle, offset, maxBytes)
	if e != nil {
		return api.ReadResult{}, e
	}
	if e = validateRead(r, resource, offset, maxBytes); e != nil {
		return api.ReadResult{}, e
	}
	return r, nil
}
func validateRead(r api.ReadResult, resource Resource, offset, maxBytes int64) error {
	if r.Chunk == nil {
		return nil
	}
	c := r.Chunk
	n := int64(len(c.Data))
	if c.Offset != offset || c.Total != resource.Size || n > maxBytes || n > resource.Size-offset || c.EOF != (offset+n == resource.Size) || (n == 0 && !c.EOF) {
		return errors.New("storage: inconsistent content chunk")
	}
	return nil
}
func (c *Client) Close(ctx context.Context, resource Resource) (api.CloseResult, error) {
	if !validResource(resource) {
		return api.CloseResult{}, errors.New("storage: invalid resource")
	}
	if e := ctx.Err(); e != nil {
		return api.CloseResult{}, e
	}
	return api.NewContentReaderClient(c.transport.WithContext(ctx)).Close(resource.Handle)
}

// Missing asks which of up to 256 canonical digests the store lacks. A digest
// the caller may not read is reported missing (STO-R14). A service from
// before Missing answers unknown_method, returned as the error.
func (c *Client) Missing(ctx context.Context, digests []string) (api.MissingResult, error) {
	if len(digests) < 1 || len(digests) > 256 {
		return api.MissingResult{}, errors.New("storage: 1 to 256 digests required")
	}
	asked := make(map[string]bool, len(digests))
	for _, digest := range digests {
		if !contentdigest.Valid(digest) {
			return api.MissingResult{}, errors.New("storage: canonical SHA256 digest required")
		}
		asked[digest] = true
	}
	if e := ctx.Err(); e != nil {
		return api.MissingResult{}, e
	}
	r, e := api.NewContentReaderClient(c.transport.WithContext(ctx)).Missing(digests)
	if e != nil {
		return api.MissingResult{}, e
	}
	if r.Outcome != api.MissingOutcomeAnswered && len(r.Missing) != 0 {
		return api.MissingResult{}, errors.New("storage: inconsistent missing result")
	}
	for _, digest := range r.Missing {
		if !asked[digest] {
			return api.MissingResult{}, errors.New("storage: inconsistent missing result")
		}
	}
	return r, nil
}
