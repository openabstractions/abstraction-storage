package service

import (
	"context"

	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
	contentdigest "github.com/openabstractions/abstraction-storage/go/digest"
)

// MaxMissingDigests is the most digests one Missing call names.
const MaxMissingDigests = 256

type missingCallKey struct{}

// MissingCallFrom reports whether ctx carries a read decision a Missing call
// asks for. Such a decision opens no handle; a policy that marks content as
// being read skips the mark for it.
func MissingCallFrom(ctx context.Context) bool {
	missing, _ := ctx.Value(missingCallKey{}).(bool)
	return missing
}

// Missing answers which of the named digests the store lacks (STO-R14). Every
// digest is decided under the read policy Open uses before any digest is
// looked up, and a digest the policy refuses is reported missing, so the
// answer depends on the store only for digests the caller may read. The call
// is forbidden when the caller may read none of them and unavailable when a
// decision cannot be made. It opens no handle and takes no handle slot.
func (c receiver) Missing(digests []string) (api.MissingResult, error) {
	result := func(s api.MissingOutcome) (api.MissingResult, error) {
		return api.MissingResult{Outcome: s, Missing: []string{}}, nil
	}
	if len(digests) < 1 || len(digests) > MaxMissingDigests {
		return result(api.MissingOutcomeInvalid)
	}
	asked := make([]string, 0, len(digests))
	seen := make(map[string]bool, len(digests))
	for _, digest := range digests {
		if !contentdigest.Valid(digest) {
			return result(api.MissingOutcomeInvalid)
		}
		if !seen[digest] {
			seen[digest] = true
			asked = append(asked, digest)
		}
	}
	if c.scope == "" {
		return result(api.MissingOutcomeForbidden)
	}
	ctx := context.WithValue(c.ctx, missingCallKey{}, true)
	readable := make(map[string]bool, len(asked))
	for _, digest := range asked {
		switch decideFor(ctx, c.scope, c.registry.readPolicy(), callerOf(c.ctx, c.peer), digest) {
		case "":
			readable[digest] = true
		case "unavailable":
			return result(api.MissingOutcomeUnavailable)
		}
	}
	// A profile keeping its own objects answers for the caller's own.
	owned := map[string]bool{}
	admitted := false
	if present := c.registry.presentFor(callerOf(c.ctx, c.peer)); present != nil {
		for _, digest := range asked {
			has, ok := present(c.ctx, c.peer, digest)
			owned[digest], admitted = has, admitted || ok
		}
	}
	if len(readable) == 0 && !admitted {
		return result(api.MissingOutcomeForbidden)
	}
	missing := []string{}
	for _, digest := range asked {
		if owned[digest] {
			continue
		}
		if !readable[digest] {
			missing = append(missing, digest)
			continue
		}
		if c.ctx.Err() != nil {
			return result(api.MissingOutcomeUnavailable)
		}
		if ref, found := c.registry.store.Find(digest); !found || ref.Digest != digest {
			missing = append(missing, digest)
		}
	}
	return api.MissingResult{Outcome: api.MissingOutcomeAnswered, Missing: missing}, nil
}
