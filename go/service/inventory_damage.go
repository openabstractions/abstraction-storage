package service

import (
	"context"
	"errors"
	"log/slog"

	identity "github.com/openabstractions/abstraction-identity"

	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
	contentdigest "github.com/openabstractions/abstraction-storage/go/digest"
)

// sourceRechecker is a designated source that serves inventory-source@1
// Recheck. A source of an earlier version answers unknown_method.
type sourceRechecker interface {
	Recheck(digest, target string) (api.SourcePage, error)
}

// ReportPolicy admits a damage report by peer on digest and target: nil
// admits, an error wrapping ErrPolicyUnavailable is a failed lookup, and any
// other error refuses.
type ReportPolicy func(ctx context.Context, peer *identity.Peer, digest, target string) error

// reportAdmitted reads the report policy: "" admits, "unavailable" for a
// failed lookup, "forbidden" otherwise.
func (c inventoryReceiver) reportAdmitted(digest, target string) string {
	if c.inventory.report == nil || c.operator {
		return "forbidden"
	}
	if c.ctx.Err() != nil {
		return "unavailable"
	}
	return policyStatus(c.ctx, c.inventory.report(c.ctx, c.peer, digest, target))
}

// ReportDamage hands a reader's report that bytes it read for digest did
// not hash to it to every designated source, whose own background hash
// decides. The inventory gate or the report policy admits the call; then
// content.read or the report policy admits digest. Every refusal reads
// not_found, so a report tells the caller nothing about the file. Nothing is
// removed here or by any source.
func (c inventoryReceiver) ReportDamage(digest, target string) (api.DamageReport, error) {
	answer := func(o api.DamageReportOutcome) (api.DamageReport, error) { return api.DamageReport{Outcome: o}, nil }
	if !contentdigest.Valid(digest) || len(target) > 1024 {
		return answer(api.DamageReportOutcomeInvalid)
	}
	if c.scope == "" {
		return answer(api.DamageReportOutcomeForbidden)
	}
	own := ""
	ownRead := false
	ownAdmits := func() string {
		if !ownRead {
			own, ownRead = c.reportAdmitted(digest, target), true
		}
		return own
	}
	for _, check := range []func() string{c.authorization, func() string { return c.readable([]string{digest}) }} {
		status := check()
		if status == "" {
			continue
		}
		switch ownAdmits() {
		case "":
		case "unavailable":
			return answer(api.DamageReportOutcomeUnavailable)
		default:
			if status == "unavailable" {
				return answer(api.DamageReportOutcomeUnavailable)
			}
			return answer(api.DamageReportOutcomeNotFound)
		}
	}
	i := c.inventory
	i.mu.Lock()
	closed := i.closed
	i.mu.Unlock()
	if closed {
		return answer(api.DamageReportOutcomeUnavailable)
	}
	program := c.reporter()
	accepted := false
	for _, d := range i.sources(c.ctx) {
		r, ok := d.Reader.(sourceRechecker)
		if !ok {
			slog.Info("storage: an inventory source cannot recheck a damage report", "source", d.Program, "reporter", program, "digest", digest)
			continue
		}
		page, err := r.Recheck(digest, target)
		var service *api.ServiceError
		switch {
		case errors.As(err, &service) && service.Code == api.ServiceErrorCodeUnknownMethod:
			slog.Warn("storage: an inventory source of an earlier version does not recheck a damage report", "source", d.Program, "reporter", program, "digest", digest)
		case err != nil:
			slog.Warn("storage: an inventory source did not take a damage report", "source", d.Program, "reporter", program, "digest", digest, "error", err)
		case page.Outcome == api.SourcePageOutcomePage:
			accepted = true
		default:
			slog.Warn("storage: an inventory source answered a damage report", "source", d.Program, "outcome", page.Outcome, "reporter", program, "digest", digest)
		}
	}
	if !accepted {
		return answer(api.DamageReportOutcomeUnavailable)
	}
	slog.Info("storage: read bytes did not hash to their digest; the owning sources hash the files again", "reporter", program, "digest", digest, "target", target)
	return answer(api.DamageReportOutcomeAccepted)
}

// reporter names the calling program for a log line.
func (c inventoryReceiver) reporter() string {
	if c.peer != nil {
		if path, _ := c.peer.Path.Get(); path != "" {
			return path
		}
	}
	return "an unnamed program"
}
