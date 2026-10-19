package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"

	casapi "github.com/openabstractions/abstraction-cas/go/api"
	storage "github.com/openabstractions/abstraction-storage/go"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
	contentdigest "github.com/openabstractions/abstraction-storage/go/digest"
)

// The write guard and the per-app budget (STO-W14, STO-W15) and the usage
// they read (STO-W16). The guard keeps the store's volume above its floor
// for every app's writes; the budget, off unless the person sets one, bounds
// each app's bytes. An app's bytes are the present objects it committed
// through this writer or names with an active declared hold, each counted
// once for that app.

// maxLedgerObjects bounds the attribution ledger. A full ledger first drops
// objects the store no longer holds; a commit that still finds it full is
// left unattributed with one report, since attribution is accounting and
// guards no boundary.
const maxLedgerObjects = 16384

// maxLedgerWriters bounds the programs one object is attributed to.
const maxLedgerWriters = 8

// maxUsageApps bounds StoreUsage.apps.
const maxUsageApps = 256

// WriterGuard configures the write guard. Space answers the store volume's
// free bytes and floor; ok false means the volume's space cannot be read, and
// the write goes ahead (download DL-R45). Budget answers the person's per-app
// budget; ok false means it is off. Ledger and LedgerPath keep which program
// committed which object. Logf receives the line each refusal writes.
type WriterGuard struct {
	Space      func() (free, floor int64, ok bool)
	Budget     func(context.Context) (budget int64, ok bool)
	Ledger     casapi.Store
	LedgerPath string
	Logf       func(string, ...any)
}

type guard struct {
	options  WriterGuard
	mu       sync.Mutex
	base     casapi.Value
	data     ledgerRecords
	fenced   bool
	reported bool
}

type ledgerWriter struct {
	AccountKind string `json:"account_kind"`
	Account     string `json:"account"`
	Program     string `json:"program"`
}

type ledgerRecords struct {
	Version int                       `json:"version"`
	Objects map[string][]ledgerWriter `json:"objects"`
}

func writerOf(n nativeOwner) ledgerWriter {
	return ledgerWriter{AccountKind: n.AccountKind, Account: n.Account, Program: n.Program}
}

func (l ledgerWriter) holder() api.Holder {
	return api.Holder{Account: l.Account, Program: l.Program, Instance: l.Program}
}

func (d ledgerRecords) valid() bool {
	if d.Version != 1 || d.Objects == nil || len(d.Objects) > maxLedgerObjects {
		return false
	}
	for digest, writers := range d.Objects {
		if !contentdigest.Valid(digest) || len(writers) == 0 || len(writers) > maxLedgerWriters {
			return false
		}
		for _, w := range writers {
			if w.Account == "" || w.Program == "" || w.AccountKind != "windows" && w.AccountKind != "posix" {
				return false
			}
		}
	}
	return true
}

// EnableWriterGuard adds the write guard and its ledger to the writer.
// Configure it after EnableWriter and before Serve. A ledger that does not
// read is started afresh with one report: it holds accounting only.
func (h *Component) EnableWriterGuard(options WriterGuard) error {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()
	if h.serving || h.ctx.Err() != nil || h.writers == nil || h.writers.guard != nil {
		return errors.New("storage: configure the write guard once, after the writer and before Serve")
	}
	if options.Space == nil || options.Budget == nil || options.Ledger == nil || !filepath.IsAbs(options.LedgerPath) {
		return errors.New("storage: the write guard requires space, budget and a service-owned ledger")
	}
	if options.Logf == nil {
		options.Logf = func(string, ...any) {}
	}
	g := &guard{options: options, data: ledgerRecords{Version: 1, Objects: map[string][]ledgerWriter{}}}
	base, err := options.Ledger.Read(options.LedgerPath)
	if err != nil {
		// The ledger is accounting: the floor and the budget stand without
		// it. A later save against the unread file fences the ledger alone.
		// The unread file is moved aside, so the fresh ledger can be saved.
		aside := options.LedgerPath + ".unreadable"
		if moveErr := os.Rename(options.LedgerPath, aside); moveErr != nil {
			err = errors.Join(err, moveErr)
		}
		h.writers.failed(fmt.Errorf("storage: the write ledger did not read and starts afresh: %w", err))
		base = casapi.Value{}
	}
	g.base = base
	if base.Data != nil {
		var data ledgerRecords
		if len(base.Data) > MaxRecordFileBytes || json.Unmarshal(base.Data, &data) != nil || !data.valid() {
			h.writers.failed(errors.New("storage: the write ledger did not read and starts afresh"))
		} else {
			g.data = data
		}
	}
	h.writers.guard = g
	return nil
}

// record attributes digest to owner after a commit.
func (g *guard) record(store WritableStore, digest string, owner nativeOwner) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fenced {
		// One report says the ledger stopped; later commits stay unattributed.
		if g.reported {
			return nil
		}
		g.reported = true
		return errors.New("storage: the write ledger changed outside this service; commits are no longer attributed")
	}
	w := writerOf(owner)
	writers := g.data.Objects[digest]
	if slices.Contains(writers, w) {
		return nil
	}
	if len(writers) >= maxLedgerWriters {
		return fmt.Errorf("storage: %s is attributed to %d programs already; %s is not recorded", digest, maxLedgerWriters, owner.Program)
	}
	if writers == nil && len(g.data.Objects) >= maxLedgerObjects {
		for d := range g.data.Objects {
			if _, ok := store.Find(d); !ok {
				delete(g.data.Objects, d)
			}
		}
		if len(g.data.Objects) >= maxLedgerObjects {
			return fmt.Errorf("storage: the write ledger is full; %s by %s is not recorded", digest, owner.Program)
		}
	}
	g.data.Objects[digest] = append(writers, w)
	return g.saveLocked()
}

func (g *guard) saveLocked() error {
	data, err := json.Marshal(g.data)
	if err != nil {
		return err
	}
	if len(data) > MaxRecordFileBytes {
		return errors.New("storage: the write ledger exceeds its limit")
	}
	if err := g.options.Ledger.Write(g.options.LedgerPath, g.base, data); err != nil {
		g.fenced = true
		return err
	}
	g.base = casapi.Value{Data: data}
	return nil
}

// attributed is every object the ledger and the active declared holds give
// each program, keyed by program.
func (g *guard) attributed(holds func() map[ledgerWriter][]string) map[ledgerWriter]map[string]bool {
	out := map[ledgerWriter]map[string]bool{}
	add := func(w ledgerWriter, digest string) {
		if out[w] == nil {
			out[w] = map[string]bool{}
		}
		out[w][digest] = true
	}
	g.mu.Lock()
	for digest, writers := range g.data.Objects {
		for _, w := range writers {
			add(w, digest)
		}
	}
	g.mu.Unlock()
	if holds != nil {
		for w, digests := range holds() {
			for _, d := range digests {
				add(w, d)
			}
		}
	}
	return out
}

// usedBy is the bytes of present objects owner committed or holds.
func (g *guard) usedBy(store WritableStore, holds func() map[ledgerWriter][]string, owner nativeOwner) (int64, map[string]bool) {
	mine := g.attributed(holds)[writerOf(owner)]
	var used int64
	for digest := range mine {
		if ref, ok := store.Find(digest); ok && ref.Size > 0 {
			used += ref.Size
		}
	}
	return used, mine
}

// room is the store volume's free bytes less what live uploads still need,
// and its floor. ok false: the volume's space cannot be read.
func (w *writers) roomLocked() (free, floor int64, ok bool) {
	free, floor, ok = w.guard.options.Space()
	if !ok {
		return 0, 0, false
	}
	for _, u := range w.uploads {
		free -= max(u.size-u.written.Load(), 0)
	}
	return max(free, 0), floor, true
}

// budgetCheck is the budget's view of one new upload, read before w.mu is
// taken, since the declared-hold table's lock is ordered before the
// writer's. admitBudgetLocked decides it under w.mu, in the same section
// that registers the upload, so concurrent uploads of one program all count.
type budgetCheck struct {
	on           bool
	used, budget int64
	program      string
}

func (c writeReceiver) budgetBefore(digest string, size int64) budgetCheck {
	w := c.writers
	g := w.guard
	if g == nil || size == 0 {
		return budgetCheck{}
	}
	if _, present := w.store.Find(digest); present {
		return budgetCheck{}
	}
	binding := nativeBindingOf(c.ctx)
	if binding == nil {
		return budgetCheck{}
	}
	budget, on := g.options.Budget(c.ctx)
	if !on {
		return budgetCheck{}
	}
	used, mine := g.usedBy(w.store, w.holds, binding.owner)
	if mine[digest] {
		return budgetCheck{}
	}
	return budgetCheck{on: true, used: used, budget: budget, program: binding.owner.Program}
}

// admitBudgetLocked refuses a new upload beyond the program's budget
// (STO-W15), counting its live uploads' remaining bytes. It runs under w.mu.
func (c writeReceiver) admitBudgetLocked(b budgetCheck, size int64) bool {
	if !b.on {
		return true
	}
	used := b.used
	for _, u := range c.writers.uploads {
		if ownsScope(c.ctx, c.scope, u.scope) {
			used += max(u.size-u.written.Load(), 0)
		}
	}
	if used+size > b.budget {
		c.writers.guard.options.Logf("storage: %s was refused a write of %d bytes: it uses %d bytes, and the person's budget for each app is %d bytes",
			b.program, size, used, b.budget)
		return false
	}
	return true
}

// admitSpaceLocked refuses a new upload whose declared bytes would leave the
// volume below its floor. It runs under w.mu so live uploads are counted.
func (c writeReceiver) admitSpaceLocked(digest string, size int64) bool {
	w := c.writers
	if w.guard == nil || size == 0 {
		return true
	}
	if _, present := w.store.Find(digest); present {
		return true
	}
	free, floor, ok := w.roomLocked()
	if !ok || free-size >= floor {
		return true
	}
	program := "an app"
	if binding := nativeBindingOf(c.ctx); binding != nil {
		program = binding.owner.Program
	}
	w.guard.options.Logf("storage: not enough disk space: a write by %s needs %d bytes and the disk has %d bytes free; OpenAbstractions keeps %d bytes free",
		program, size, free, floor)
	return false
}

// Usage answers the bound calling program's own room (content-writer@1
// Usage): its accounting and the volume's free space, nothing of another
// program.
func (c writeReceiver) Usage() (api.WriterUsageResult, error) {
	w := c.writers
	if c.scope == "" {
		return api.WriterUsageResult{Outcome: api.WriterUsageOutcomeForbidden}, nil
	}
	g := w.guard
	binding := nativeBindingOf(c.ctx)
	if g == nil || binding == nil {
		return api.WriterUsageResult{Outcome: api.WriterUsageOutcomeUnavailable}, nil
	}
	used, _ := g.usedBy(w.store, w.holds, binding.owner)
	w.mu.Lock()
	free, floor, ok := w.roomLocked()
	w.mu.Unlock()
	if !ok {
		return api.WriterUsageResult{Outcome: api.WriterUsageOutcomeUnavailable}, nil
	}
	usage := &api.WriterUsage{Free: free, Floor: floor, Used: used}
	if budget, on := g.options.Budget(c.ctx); on {
		usage.Budget = &budget
	}
	return api.WriterUsageResult{Outcome: api.WriterUsageOutcomeAvailable, Usage: usage}, nil
}

// storeUsage answers content-remover@1 Usage for the operator.
func (w *writers) storeUsage(ctx context.Context, list func(int) ([]storage.Ref, error)) (api.StoreUsage, bool) {
	g := w.guard
	if g == nil {
		return api.StoreUsage{}, false
	}
	refs, err := list(MaxInventoryRecords)
	if err != nil {
		return api.StoreUsage{}, false
	}
	sizes := make(map[string]int64, len(refs))
	var total int64
	for _, ref := range refs {
		if ref.Size > 0 && contentdigest.Valid(ref.Digest) {
			if _, seen := sizes[ref.Digest]; !seen {
				total += ref.Size
			}
			sizes[ref.Digest] = ref.Size
		}
	}
	attributed := map[string]bool{}
	var apps []api.ApplicationUsage
	for writer, digests := range g.attributed(w.holds) {
		app := api.ApplicationUsage{Holder: writer.holder()}
		for d := range digests {
			if size, ok := sizes[d]; ok {
				app.Bytes += size
				app.Count++
				attributed[d] = true
			}
		}
		if app.Count > 0 {
			apps = append(apps, app)
		}
	}
	sort.Slice(apps, func(i, j int) bool {
		if apps[i].Bytes != apps[j].Bytes {
			return apps[i].Bytes > apps[j].Bytes
		}
		return apps[i].Holder.Program < apps[j].Holder.Program
	})
	if len(apps) > maxUsageApps {
		apps = apps[:maxUsageApps]
	}
	out := api.StoreUsage{Applications: append([]api.ApplicationUsage{}, apps...), Unattributed: total}
	for d := range attributed {
		out.Unattributed -= sizes[d]
	}
	w.mu.Lock()
	free, floor, ok := w.roomLocked()
	w.mu.Unlock()
	if !ok {
		return api.StoreUsage{}, false
	}
	out.Free, out.Floor = free, floor
	if budget, on := g.options.Budget(ctx); on {
		out.Budget = &budget
	}
	return out, true
}
