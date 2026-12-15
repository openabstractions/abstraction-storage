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

// Transport is the frame transport the client calls through, the one
// NewWithTransport received with the client's defaults.
func (c *Client) Transport() listen.FrameClient { return c.transport }

// NewWithTransport retains the caller's endpoint, server trust and waiting limits.
func NewWithTransport(transport listen.FrameClient) *Client {
	return &Client{transport.WithDefaults(5*time.Second, 1<<20)}
}
func validResource(r Resource) bool {
	return r.Handle != "" && len(r.Handle) <= 128 && r.Size >= 0 && r.Verification == api.VerificationUnverified && contentdigest.Valid(r.Digest)
}
func (c *Client) open(ctx context.Context, digest string) (api.OpenResult, error) {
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
func (c *Client) read(ctx context.Context, resource Resource, offset, maxBytes int64) (api.ReadResult, error) {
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
func (c *Client) close(ctx context.Context, resource Resource) (api.CloseResult, error) {
	if !validResource(resource) {
		return api.CloseResult{}, errors.New("storage: invalid resource")
	}
	if e := ctx.Err(); e != nil {
		return api.CloseResult{}, e
	}
	return api.NewContentReaderClient(c.transport.WithContext(ctx)).Close(resource.Handle)
}
