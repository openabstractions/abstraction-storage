package service

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	casapi "github.com/openabstractions/abstraction-cas/go/api"
	storage "github.com/openabstractions/abstraction-storage/go"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
)

type guardCase struct {
	component *Component
	store     *storage.ContentStore
	mu        sync.Mutex
	free      int64
	floor     int64
	readable  bool
	budget    int64
	budgetOn  bool
	logs      []string
}

func newGuardCase(t *testing.T) *guardCase {
	t.Helper()
	store, err := storage.NewContentStore("runtime-content", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	component, err := NewComponent(store, permit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { component.Close() })
	g := &guardCase{component: component, store: store, free: 1 << 30, floor: 100, readable: true}
	records := casapi.BoundedFileStore{MaxBytes: MaxRecordFileBytes}
	if err := component.EnableWriter(permit, 1<<20, records, filepath.Join(t.TempDir(), "writer-records.json")); err != nil {
		t.Fatal(err)
	}
	if err := component.EnableWriterGuard(WriterGuard{
		Space: func() (int64, int64, bool) {
			g.mu.Lock()
			defer g.mu.Unlock()
			return g.free, g.floor, g.readable
		},
		Budget: func(context.Context) (int64, bool) {
			g.mu.Lock()
			defer g.mu.Unlock()
			return g.budget, g.budgetOn
		},
		Ledger:     records,
		LedgerPath: filepath.Join(t.TempDir(), "writer-ledger.json"),
		Logf: func(format string, args ...any) {
			g.mu.Lock()
			g.logs = append(g.logs, format)
			g.mu.Unlock()
		},
	}); err != nil {
		t.Fatal(err)
	}
	return g
}

// receiver is the writer as program sees it: a bound native caller.
func (g *guardCase) receiver(t *testing.T, program string) writeReceiver {
	native := nativeOwner{AccountKind: "windows", Account: "owner", Program: program, Executable: program}
	ctx := context.WithValue(t.Context(), nativeBindingKey{}, &nativeBinding{owner: native, legacy: "legacy:" + program})
	return writeReceiver{writers: g.component.writers, scope: native.scope(), ctx: ctx}
}

func (g *guardCase) commit(t *testing.T, w writeReceiver, request string, body []byte) {
	t.Helper()
	begin, _ := w.Begin(request, named(body), int64(len(body)))
	if begin.Outcome != api.BeginOutcomeStarted {
		t.Fatalf("begin %s: %+v", request, begin)
	}
	if out, _ := w.Append(begin.Upload.Handle, 0, body); out.Outcome != api.AppendOutcomeAccepted {
		t.Fatalf("append: %+v", out)
	}
	if out, _ := w.Commit(begin.Upload.Handle); out.Outcome != api.CommitOutcomeCommitted {
		t.Fatalf("commit: %+v", out)
	}
}

// STO-W14: a write that would leave the volume below its floor is refused
// exhausted before any byte is staged, counting the bytes live uploads still
// need; Usage names the free bytes and the floor. A volume whose space
// cannot be read takes the write.
func TestWriterGuardKeepsTheDiskFloor(t *testing.T) {
	g := newGuardCase(t)
	g.free, g.floor = 1000, 600
	w := g.receiver(t, `C:\apps\one.exe`)
	big := bytes.Repeat([]byte("a"), 500)
	if out, _ := w.Begin("request-big-0000000001", named(big), int64(len(big))); out.Outcome != api.BeginOutcomeExhausted {
		t.Fatalf("a write below the floor: %+v", out)
	}
	if len(g.logs) != 1 || !strings.Contains(g.logs[0], "OpenAbstractions keeps") {
		t.Fatalf("refusal log %q", g.logs)
	}
	small := bytes.Repeat([]byte("b"), 300)
	live, _ := w.Begin("request-small-00000001", named(small), int64(len(small)))
	if live.Outcome != api.BeginOutcomeStarted {
		t.Fatalf("a write above the floor: %+v", live)
	}
	usage, _ := w.Usage()
	if usage.Outcome != api.WriterUsageOutcomeAvailable || usage.Usage.Free != 700 || usage.Usage.Floor != 600 || usage.Usage.Budget != nil {
		t.Fatalf("usage %+v %+v", usage, usage.Usage)
	}
	other := bytes.Repeat([]byte("c"), 200)
	if out, _ := w.Begin("request-other-00000001", named(other), int64(len(other))); out.Outcome != api.BeginOutcomeExhausted {
		t.Fatalf("a write the live upload's bytes leave no room for: %+v", out)
	}
	g.readable = false
	if out, _ := w.Begin("request-other-00000001", named(other), int64(len(other))); out.Outcome != api.BeginOutcomeStarted {
		t.Fatalf("an unreadable volume refused: %+v", out)
	}
}

// STO-W15, STO-W16: with the person's per-app budget on, an app's new bytes
// beyond it are refused exhausted; content it already holds and content
// another app stored stay writable. Off by default. The operator's usage
// lists each app's committed bytes.
func TestWriterBudgetCountsEachAppsBytes(t *testing.T) {
	g := newGuardCase(t)
	one, two := g.receiver(t, `C:\apps\one.exe`), g.receiver(t, `C:\apps\two.exe`)
	first := bytes.Repeat([]byte("1"), 60)
	g.commit(t, one, "request-first-00000001", first)
	g.budget, g.budgetOn = 100, true
	second := bytes.Repeat([]byte("2"), 50)
	if out, _ := one.Begin("request-second-0000001", named(second), int64(len(second))); out.Outcome != api.BeginOutcomeExhausted {
		t.Fatalf("a write beyond the budget: %+v", out)
	}
	usage, _ := one.Usage()
	if usage.Usage == nil || usage.Usage.Used != 60 || usage.Usage.Budget == nil || *usage.Usage.Budget != 100 {
		t.Fatalf("usage %+v", usage.Usage)
	}
	if out, _ := one.Begin("request-again-00000001", named(first), int64(len(first))); out.Outcome == api.BeginOutcomeExhausted {
		t.Fatalf("content the app already stored was refused: %+v", out)
	}
	g.commit(t, two, "request-two-0000000001", second)
	// Usage is the bound caller's own room: neither program reads the other's bytes.
	if mine, _ := two.Usage(); mine.Usage == nil || mine.Usage.Used != int64(len(second)) {
		t.Fatalf("the second program's usage %+v", mine.Usage)
	}
	if mine, _ := one.Usage(); mine.Usage == nil || mine.Usage.Used != int64(len(first)) {
		t.Fatalf("the first program's usage %+v", mine.Usage)
	}
	third := bytes.Repeat([]byte("3"), 30)
	g.commit(t, one, "request-third-00000001", third)
	g.budgetOn = false
	fourth := bytes.Repeat([]byte("4"), 80)
	g.commit(t, one, "request-fourth-0000001", fourth)
	store, ok := g.component.writers.storeUsage(t.Context(), g.store.List)
	if !ok || len(store.Applications) != 2 || store.Applications[0].Holder.Program != `C:\apps\one.exe` || store.Applications[0].Bytes != 170 || store.Applications[0].Count != 3 ||
		store.Applications[1].Bytes != 50 || store.Unattributed != 0 || store.Budget != nil {
		t.Fatalf("store usage %+v", store)
	}
}

// STO-W15: one program's live uploads count against its budget, so
// concurrent Begins cannot each pass it.
func TestWriterBudgetCountsLiveUploads(t *testing.T) {
	g := newGuardCase(t)
	g.budget, g.budgetOn = 100, true
	w := g.receiver(t, `C:\apps\one.exe`)
	first := bytes.Repeat([]byte("x"), 60)
	if out, _ := w.Begin("request-live-000000001", named(first), int64(len(first))); out.Outcome != api.BeginOutcomeStarted {
		t.Fatalf("first: %+v", out)
	}
	second := bytes.Repeat([]byte("y"), 50)
	if out, _ := w.Begin("request-live-000000002", named(second), int64(len(second))); out.Outcome != api.BeginOutcomeExhausted {
		t.Fatalf("a second upload beyond the budget: %+v", out)
	}
}

// STO-W14: a ledger that does not read leaves the floor in force.
func TestWriterGuardStandsWithoutItsLedger(t *testing.T) {
	store, err := storage.NewContentStore("runtime-content", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	component, err := NewComponent(store, permit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { component.Close() })
	records := casapi.BoundedFileStore{MaxBytes: MaxRecordFileBytes}
	if err := component.EnableWriter(permit, 1<<20, records, filepath.Join(t.TempDir(), "writer-records.json")); err != nil {
		t.Fatal(err)
	}
	unreadable := t.TempDir() // a folder where the ledger file would be
	free := int64(100)
	if err := component.EnableWriterGuard(WriterGuard{Space: func() (int64, int64, bool) { return free, 600, true },
		Budget: func(context.Context) (int64, bool) { return 0, false }, Ledger: records, LedgerPath: unreadable}); err != nil {
		t.Fatalf("the guard refused to start without its ledger: %v", err)
	}
	g := &guardCase{component: component}
	body := []byte("abc")
	w := g.receiver(t, `C:\apps\one.exe`)
	if out, _ := w.Begin("request-floor-00000001", named(body), int64(len(body))); out.Outcome != api.BeginOutcomeExhausted {
		t.Fatalf("the floor without a ledger: %+v", out)
	}
	// The unread ledger was moved aside, and the fresh one records commits.
	free = 1 << 30
	g.commit(t, w, "request-after-00000001", body)
	if usage, _ := w.Usage(); usage.Usage == nil || usage.Usage.Used != int64(len(body)) {
		t.Fatalf("a commit after a fresh start was not attributed: %+v", usage.Usage)
	}
}
