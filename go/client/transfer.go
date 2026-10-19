package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"

	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
)

// ErrDigestMismatch reports bytes that do not hash to the digest they were
// read by (STO-R7). The caller discards what was written.
var ErrDigestMismatch = errors.New("storage: content does not match its digest")

// ReadVerified copies the object named by digest into w, hashing as it goes,
// and returns the byte count once the bytes match the digest. It opens and
// closes its own handle and reopens once after a changed or gap outcome. A
// refusal arrives as *OutcomeError; a hash mismatch as ErrDigestMismatch, after
// the bytes were written to w. Each call keeps the client's per-call budget.
func (c *Client) ReadVerified(ctx context.Context, digest string, w io.Writer) (int64, error) {
	hash := sha256.New()
	out := io.MultiWriter(hash, w)
	var offset int64
	for attempt := 0; ; attempt++ {
		interrupted, err := c.readFrom(ctx, digest, &offset, out)
		if err != nil {
			return offset, err
		}
		if interrupted == "" {
			break
		}
		if attempt == 1 {
			return offset, &OutcomeError{"read", interrupted}
		}
	}
	if "sha256:"+hex.EncodeToString(hash.Sum(nil)) != digest {
		return offset, ErrDigestMismatch
	}
	return offset, nil
}

// readFrom opens digest and copies its chunks from *offset to out, advancing
// *offset. It returns the changed or gap outcome that interrupted the handle,
// or "" at the end of the object.
func (c *Client) readFrom(ctx context.Context, digest string, offset *int64, out io.Writer) (string, error) {
	opened, err := c.Open(ctx, digest)
	if err != nil {
		return "", err
	}
	if opened.Outcome != api.OpenOutcomeOpened {
		return "", &OutcomeError{"open", opened.Outcome.String()}
	}
	resource := *opened.Resource
	//unchecked: releasing a read-only handle; an unreleased one expires after 30 idle seconds (STO-R8)
	defer c.Close(context.WithoutCancel(ctx), resource)
	if *offset > resource.Size {
		return "", ErrDigestMismatch
	}
	for {
		chunk, err := c.Read(ctx, resource, *offset, MaxAppendBytes)
		if err != nil {
			return "", err
		}
		switch chunk.Outcome {
		case api.ReadOutcomeData:
		case api.ReadOutcomeChanged, api.ReadOutcomeGap:
			return chunk.Outcome.String(), nil
		default:
			return "", &OutcomeError{"read", chunk.Outcome.String()}
		}
		if _, err := out.Write(chunk.Chunk.Data); err != nil {
			return "", err
		}
		*offset += int64(len(chunk.Chunk.Data))
		if chunk.Chunk.EOF {
			return "", nil
		}
	}
}
