package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"

	"github.com/openabstractions/abstraction-identity/go/budget"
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
//
// Reads run ahead of the writer. The number in flight starts at one and grows
// by one each time out is ready for the next chunk before it has arrived, up
// to the host's processor count (runtime.GOMAXPROCS), one caller's share of calls at once. Under
// budget.Calls each call holds a slot: the first read waits for one, and a further
// read starts only while one is free, in place of the processor count. A
// writer slower than the reads keeps it where it is. A read the service did
// not answer halves the number and starts again from it; at one, its error is
// the call's. Chunks are written in order, and a short chunk restarts the
// reads after it.
func (c *Client) readFrom(ctx context.Context, digest string, offset *int64, out io.Writer) (string, error) {
	slots := budget.CallsOf(ctx)
	if slots != nil {
		if err := slots.Take(ctx); err != nil {
			return "", err
		}
	}
	opened, err := c.open(ctx, digest)
	if slots != nil {
		slots.Give()
	}
	if err != nil {
		return "", err
	}
	if opened.Outcome != api.OpenOutcomeOpened {
		return "", &OutcomeError{"open", opened.Outcome.String()}
	}
	resource := *opened.Resource
	//unchecked: releasing a read-only handle; an unreleased one expires after 30 idle seconds (STO-R8)
	defer c.close(context.WithoutCancel(ctx), resource)
	if *offset > resource.Size {
		return "", ErrDigestMismatch
	}
	type pending struct {
		at     int64
		done   chan struct{}
		cancel context.CancelFunc
		got    api.ReadResult
		err    error
	}
	var ahead []*pending
	next := *offset
	depth := 1
	launch := func() {
		// A share that shrank since depth grew shrinks the window with it.
		depth = max(1, min(depth, budget.Window(slots)))
		for len(ahead) < depth && (next < resource.Size || next == *offset && len(ahead) == 0) {
			if slots != nil {
				if len(ahead) == 0 {
					if slots.Take(ctx) != nil {
						return
					}
				} else if !slots.TryTake() {
					return
				}
			}
			read, cancel := context.WithCancel(ctx)
			p := &pending{at: next, done: make(chan struct{}), cancel: cancel}
			go func() {
				defer close(p.done)
				if slots != nil {
					defer slots.Give()
				}
				p.got, p.err = c.read(read, resource, p.at, MaxAppendBytes)
			}()
			ahead = append(ahead, p)
			next += MaxAppendBytes
		}
	}
	drain := func() {
		for _, p := range ahead {
			p.cancel()
		}
		for _, p := range ahead {
			<-p.done
		}
		ahead = nil
	}
	defer drain()
	for {
		launch()
		if len(ahead) == 0 {
			return "", ctx.Err()
		}
		p := ahead[0]
		select {
		case <-p.done:
		default:
			// The window counts reads started and not yet written, so a late
			// first chunk never lets finished ones pile up past the share.
			if depth < budget.Window(slots) && (slots == nil || slots.Free()) {
				depth++
				launch()
			}
			<-p.done
		}
		ahead[0] = nil
		ahead = ahead[1:]
		p.cancel()
		if p.err != nil {
			if depth == 1 || ctx.Err() != nil {
				return "", p.err
			}
			// The service took fewer reads at once than were sent: half as
			// many start again from the first one it did not answer.
			depth /= 2
			drain()
			next = *offset
			continue
		}
		chunk := p.got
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
		if *offset != p.at+MaxAppendBytes {
			// A short chunk: the reads already started name the wrong offsets.
			drain()
			next = *offset
		}
	}
}
