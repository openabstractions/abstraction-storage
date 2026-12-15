package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	casapi "github.com/openabstractions/abstraction-cas/go/api"
	identity "github.com/openabstractions/abstraction-identity"
	storage "github.com/openabstractions/abstraction-storage/go"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
)

// waitBed is one committed file under inline removal with a test clock: a
// wait advances the clock instead of sleeping.
type waitBed struct {
	store  *storage.ContentStore
	issuer removalReceiver
	now    time.Time
	grace  time.Duration
	waited int
	// window names the Panel process the calls come from.
	window     string
	duringWait func()
}

func newWaitBed(t *testing.T) *waitBed {
	t.Helper()
	store, err := storage.NewContentStore("runtime-content", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ref, err := store.Place(digestA, 3)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.Path(ref), []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.Commit(ref); err != nil {
		t.Fatal(err)
	}
	component, err := NewComponent(store, permit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { component.Close() })
	b := &waitBed{store: store, now: time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC), grace: 30 * time.Second}
	opts := RemovalOptions{
		Gate:  func(context.Context, *identity.Peer, string) error { return nil },
		Holds: permit, Sources: func(context.Context) []DesignatedSource {
			catalogue := &fakeSource{verify: sourcePage([]api.Store{{Name: "models", Placement: api.PlacementLocal}}, nil, nil, nil, "")}
			return []DesignatedSource{{Program: "inventoryd", Stores: []string{"models"}, Reader: catalogue}}
		},
		InlineAnswer:   func(context.Context, *identity.Peer, string, string, string, string, int64) error { return nil },
		CompleteInline: func(context.Context, string) error { return nil },
		WithoutLease:   func(_ context.Context, _ string, action func() error) error { return action() },
		Records:        casapi.BoundedFileStore{MaxBytes: MaxRecordFileBytes}, RecordPath: filepath.Join(t.TempDir(), "holds.json"),
		Grace: b.grace,
	}
	if err := component.EnableRemoval(opts); err != nil {
		t.Fatal(err)
	}
	component.removals.now = func() time.Time { return b.now }
	b.window = "panel-1"
	component.removals.session = func(*identity.Peer) string { return b.window }
	component.removals.wait = func(_ context.Context, d time.Duration) error {
		b.waited++
		b.now = b.now.Add(d)
		if b.duringWait != nil {
			b.duringWait()
		}
		return nil
	}
	path := filepath.Join(store.Root(), "panel.exe")
	owner := nativeOwner{AccountKind: "windows", Account: "account", Program: identity.NormalizeSubjectProgram(path), Executable: path}
	b.issuer = removalReceiver{removal: component.removals, registry: component.registry, scope: owner.scope(),
		ctx: context.WithValue(t.Context(), nativeBindingKey{}, &nativeBinding{owner: owner})}
	return b
}

// ticket answers the catalogue's ticket after a pair of checks Grace apart.
func (b *waitBed) ticket(t *testing.T) string {
	t.Helper()
	catalogue := removalSource{b.issuer}
	if _, err := catalogue.Verify(digestA); err != nil {
		t.Fatal(err)
	}
	b.now = b.now.Add(b.grace)
	page, err := catalogue.Verify(digestA)
	if err != nil || page.Outcome != api.SourcePageOutcomePage || len(page.Objects) != 1 {
		t.Fatalf("no ticket: %+v %v", page, err)
	}
	return page.Objects[0].Object.Locator
}

// A Remove whose ticket and pair aged (a click ten minutes after the
// listing) is decided by a fresh pair made after it, and removes the file
// the ticket names.
func TestInlineRemovalInAnAgedPairWaitsForAFreshPair(t *testing.T) {
	b := newWaitBed(t)
	ticket := b.ticket(t)
	b.now = b.now.Add(10 * time.Minute)
	got, err := b.issuer.Remove(ticket)
	if err != nil || got.Outcome != api.RemoveOutcomeRemoved {
		t.Fatalf("Remove: %+v %v, want removed", got, err)
	}
	if b.waited == 0 {
		t.Fatal("the removal did not wait for a fresh pair")
	}
	if _, ok := b.store.Find(digestA); ok {
		t.Fatal("the file stayed")
	}
}

// A file replaced while the removal waits is not the file the ticket
// names: nothing is removed.
func TestInlineRemovalWaitRemovesNothingWhenTheFileWasReplaced(t *testing.T) {
	b := newWaitBed(t)
	ticket := b.ticket(t)
	b.now = b.now.Add(10 * time.Minute)
	b.duringWait = func() {
		ref, ok := b.store.Find(digestA)
		if !ok {
			t.Fatal("file missing")
		}
		path := b.store.Path(ref)
		os.Chmod(path, 0o600)
		if err := os.WriteFile(path, []byte("abc"), 0o600); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(path, b.now, b.now.Add(time.Hour))
	}
	got, err := b.issuer.Remove(ticket)
	if err != nil || got.Outcome == api.RemoveOutcomeRemoved {
		t.Fatalf("Remove: %+v %v, want the replaced file kept", got, err)
	}
	if _, ok := b.store.Find(digestA); !ok {
		t.Fatal("the replaced file was removed")
	}
}

// Checks made while a pair lives keep it alive: a ticket issued long after
// the first check still finds a pair, with no wait.
func TestInlineRemovalPairRenewsWhileChecked(t *testing.T) {
	b := newWaitBed(t)
	b.ticket(t)
	catalogue := removalSource{b.issuer}
	var ticket string
	for range 20 {
		b.now = b.now.Add(2 * b.grace)
		page, err := catalogue.Verify(digestA)
		if err != nil || page.Outcome != api.SourcePageOutcomePage || len(page.Objects) != 1 {
			t.Fatalf("the pair lapsed while it was checked: %+v %v", page, err)
		}
		ticket = page.Objects[0].Object.Locator
	}
	got, err := b.issuer.Remove(ticket)
	if err != nil || got.Outcome != api.RemoveOutcomeRemoved || b.waited != 0 {
		t.Fatalf("Remove: %+v %v after %d waits, want removed at once", got, err, b.waited)
	}
}

// A ticket is worth nothing to another Panel window: once the window that
// listed the row closed, its aged ticket removes nothing.
func TestInlineRemovalAgedTicketDiesWithItsPanelWindow(t *testing.T) {
	b := newWaitBed(t)
	ticket := b.ticket(t)
	b.now = b.now.Add(10 * time.Minute)
	b.window = "panel-2"
	got, err := b.issuer.Remove(ticket)
	if err != nil || got.Outcome != api.RemoveOutcomeForbidden {
		t.Fatalf("Remove: %+v %v, want forbidden", got, err)
	}
	b.window = ""
	if got, err := b.issuer.Remove(ticket); err != nil || got.Outcome != api.RemoveOutcomeForbidden {
		t.Fatalf("Remove from an unknown process: %+v %v, want forbidden", got, err)
	}
	if _, ok := b.store.Find(digestA); !ok {
		t.Fatal("a closed window's ticket removed the file")
	}
}
