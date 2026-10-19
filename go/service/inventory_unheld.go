package service

import (
	"sort"
	"time"

	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
)

// Unheld answers where the host keeps the declared-hold table of holds@1
// (STO-I10). An item is a cleanup candidate once two compositions at least
// grace apart, and every declared hold on it, agree that no app holds it:
// no active declared hold names it or one of its digests, no source reports
// a hold on it, and no dangling reference wants its digest. A hold released
// between the two compositions restarts the wait. A host without the table
// answers unavailable (STO-I8).

// unheldKey binds an Unheld continuation to Unheld; no store name holds a
// NUL byte.
const unheldKey = "\x00unheld"

type unheldMark struct {
	since time.Time
	size  int64
	mod   string
}

type unheldCandidate struct {
	key      string
	rec      record
	size     int64
	modified string
	digests  []string
}

func (c inventoryReceiver) Unheld(continuation string, limit int64) (api.InventoryPage, error) {
	if limit < 1 || limit > MaxInventoryPage {
		return inventoryRefusal(api.InventoryOutcomeInvalid)
	}
	if status := c.authorization(); status != "" {
		return inventoryRefusal(inventoryOutcome(status))
	}
	r := c.removal
	if r == nil {
		return inventoryRefusal(api.InventoryOutcomeUnavailable)
	}
	page, err := c.listFrozen(unheldKey, continuation, limit, c.composeUnheld)
	if err == nil && page.Outcome == api.InventoryOutcomePage {
		page.GraceMs = r.options.Grace.Milliseconds()
		page.AuditRetentionMs = holdAuditRetention.Milliseconds()
	}
	return page, err
}

// composeUnheld takes one observation and answers the items unheld at it and
// at an earlier one at least grace before, oldest first.
func (c inventoryReceiver) composeUnheld() ([]api.Store, []record, string) {
	i, r := c.inventory, c.removal
	stores, records, status := i.compose(c.ctx)
	if status != "" {
		return nil, nil, status
	}
	observed := map[string]bool{}
	var candidates []unheldCandidate
	for _, rec := range records {
		switch {
		case rec.manifest != nil:
			m := rec.manifest
			if len(m.Holds) != 0 {
				for _, d := range rec.digests {
					observed[d] = true
				}
				continue
			}
			candidates = append(candidates, unheldCandidate{key: "m\x00" + m.Manifest.Store + "\x00" + m.Manifest.ID, rec: rec,
				digests: append([]string{m.Manifest.ID}, rec.digests...)})
		case rec.object != nil:
			o := rec.object
			if len(o.Holds) != 0 {
				for _, d := range rec.digests {
					observed[d] = true
				}
				continue
			}
			candidates = append(candidates, unheldCandidate{key: "o\x00" + o.Store + "\x00" + o.Object.Locator, rec: rec,
				size: o.Object.Size, modified: o.Object.Modified, digests: rec.digests})
		case rec.dangling != nil:
			if d := rec.dangling.ExpectedDigest; d != "" {
				observed[d] = true
			}
		}
	}
	refs, err := r.store.List(MaxInventoryRecords)
	if err != nil {
		return nil, nil, "unavailable"
	}
	own := api.Store{Name: r.store.Name(), Program: "openabstractions", Locator: r.store.Name(), Rule: "committed runtime content",
		Present: true, Errors: []api.StoreError{}, Placement: api.PlacementLocal}
	stores = append(stores, own)
	r.mu.Lock()
	now := r.now()
	declared := map[string]bool{}
	ended := map[string]time.Time{}
	for _, h := range r.data.Holds {
		if h.active(now) {
			declared[h.Hold.Target] = true
		} else if end := h.end(); end.After(ended[h.Hold.Target]) {
			ended[h.Hold.Target] = end
		}
	}
	r.mu.Unlock()
	for _, ref := range refs {
		if declared[ref.Digest] || observed[ref.Digest] {
			continue
		}
		proof, err := r.store.ObserveRemoval(c.ctx, ref.Digest)
		if err != nil {
			continue
		}
		o := removalSourceObject(own.Name, ref.Digest, proof.Size(), proof.Modified())
		candidates = append(candidates, unheldCandidate{key: "o\x00" + own.Name + "\x00" + ref.Digest,
			rec: record{object: &o, digests: []string{ref.Digest}}, size: proof.Size(), modified: o.Object.Modified, digests: []string{ref.Digest}})
	}
	grace := r.options.Grace
	i.mu.Lock()
	marks := make(map[string]unheldMark, len(candidates))
	var due []unheldCandidate
	for _, cand := range candidates {
		held := false
		var restart time.Time
		for _, d := range cand.digests {
			held = held || declared[d] || observed[d]
			if end := ended[d]; end.After(restart) {
				restart = end
			}
		}
		if held {
			continue
		}
		since := now
		if old, ok := i.unheld[cand.key]; ok && old.size == cand.size && old.mod == cand.modified {
			since = old.since
		}
		if restart.After(since) {
			since = restart
		}
		if len(marks) < MaxInventoryRecords {
			marks[cand.key] = unheldMark{since: since, size: cand.size, mod: cand.modified}
		}
		if now.Sub(since) >= grace && since.Before(now) {
			due = append(due, cand)
		}
	}
	i.unheld = marks
	i.mu.Unlock()
	sort.SliceStable(due, func(a, b int) bool {
		if due[a].modified != due[b].modified {
			// An item with no modification time sorts after the dated ones.
			if due[a].modified == "" || due[b].modified == "" {
				return due[b].modified == ""
			}
			return olderStamp(due[a].modified, due[b].modified)
		}
		return due[a].key < due[b].key
	})
	out := make([]record, 0, len(due))
	for _, cand := range due {
		out = append(out, cand.rec)
	}
	return stores, out, ""
}

func olderStamp(a, b string) bool {
	ta, ea := time.Parse(time.RFC3339Nano, a)
	tb, eb := time.Parse(time.RFC3339Nano, b)
	if ea != nil || eb != nil {
		return a < b
	}
	return ta.Before(tb)
}
