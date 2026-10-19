package service

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	casapi "github.com/openabstractions/abstraction-cas/go/api"
	identity "github.com/openabstractions/abstraction-identity"
	storage "github.com/openabstractions/abstraction-storage/go"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
)

const digestC = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

func commitFixture(t *testing.T, store *storage.ContentStore, digest string, body []byte) {
	t.Helper()
	ref, err := store.Place(digest, int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.Path(ref), body, 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.Commit(ref); err != nil {
		t.Fatal(err)
	}
}

type removalBed struct {
	component *Component
	store     *storage.ContentStore
	now       time.Time
	source    *fakeSource
	models    *fakeModels
	answered  []string
	// leaseCalls counts lease checks; busyOnCall makes that one find a lease.
	leaseCalls, busyOnCall int
}

func newRemovalBed(t *testing.T) *removalBed {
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
	b := &removalBed{component: component, store: store, now: time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC),
		models: &fakeModels{objects: map[string]StoredModel{}}}
	b.source = &fakeSource{pages: []api.SourcePage{sourcePage([]api.Store{store_("models")}, nil, nil, nil, "")},
		verify: sourcePage([]api.Store{store_("models")}, nil, nil, nil, "")}
	sources := func(context.Context) []DesignatedSource {
		return []DesignatedSource{{Program: "inventoryd", Stores: []string{"models"}, Reader: b.source}}
	}
	if err := component.EnableInventory(permit, sources); err != nil {
		t.Fatal(err)
	}
	if err := component.EnableRemoval(RemovalOptions{
		Gate: permit, Holds: permit, Read: permit, Sources: sources, Models: b.models,
		InlineAnswer: func(_ context.Context, _ *identity.Peer, store, digest, _, _ string, _ int64) error {
			b.answered = append(b.answered, store+" "+digest)
			return nil
		},
		CompleteInline: func(context.Context, string) error { return nil },
		WithoutLease: func(_ context.Context, _ string, action func() error) error {
			b.leaseCalls++
			if b.leaseCalls == b.busyOnCall {
				return storage.ErrRemovalBusy
			}
			return action()
		},
		Records: casapi.BoundedFileStore{MaxBytes: MaxRecordFileBytes}, RecordPath: filepath.Join(t.TempDir(), "holds.json"),
		Grace: 30 * time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	component.removals.now = func() time.Time { return b.now }
	return b
}

func store_(name string) api.Store {
	return api.Store{Name: name, Program: "ollama", Locator: "opaque:" + name, Rule: "a default location", Present: true,
		Errors: []api.StoreError{}, Placement: api.PlacementLocal}
}

func (b *removalBed) caller(t *testing.T, name string) (inventoryReceiver, removalReceiver, holdsReceiver) {
	path := filepath.Join(b.store.Root(), name+".exe")
	owner := nativeOwner{AccountKind: "windows", Account: "owner", Program: identity.NormalizeSubjectProgram(path), Executable: path}
	ctx := context.WithValue(t.Context(), nativeBindingKey{}, &nativeBinding{owner: owner})
	c := b.component
	return inventoryReceiver{inventory: c.inventory, removal: c.removals, scope: owner.scope(), ctx: ctx},
		removalReceiver{removal: c.removals, registry: c.registry, scope: owner.scope(), ctx: ctx},
		holdsReceiver{removal: c.removals, scope: owner.scope(), ctx: ctx}
}

func unheldDigests(t *testing.T, i inventoryReceiver) []string {
	t.Helper()
	page, err := i.Unheld("", MaxInventoryPage)
	if err != nil || page.Outcome != api.InventoryOutcomePage || page.GraceMs != 30000 || page.AuditRetentionMs != holdAuditRetention.Milliseconds() {
		t.Fatalf("Unheld: %+v %v", page, err)
	}
	var out []string
	for _, o := range page.Objects {
		out = append(out, o.Store+" "+o.Object.Digest)
	}
	return out
}

// STO-I10: Unheld reports content no app holds only once two observations
// grace apart agree. A declared hold keeps its content off the list, a
// source's hold keeps it off, and a release restarts the wait.
func TestUnheldNeedsTwoAgreeingObservations(t *testing.T) {
	b := newRemovalBed(t)
	for _, d := range []string{digestA, digestB, digestC} {
		commitFixture(t, b.store, d, []byte("abc"))
	}
	held := strayObject("models", "blob-c", digestC)
	held.Holds = []api.Hold{observedHold("1", digestC, "inventoryd")}
	b.source.pages = []api.SourcePage{sourcePage([]api.Store{store_("models")}, nil, []api.ObjectHolders{held, strayObject("models", "blob-loose", "")}, nil, "")}
	inventory, _, holds := b.caller(t, "app")
	hold, _ := holds.Hold("request-hold-000000001", digestA, "pinned", api.LifetimeUntilReleased, 0)
	if hold.Outcome != api.HoldOutcomeHeld {
		t.Fatalf("hold: %+v", hold)
	}
	if got := unheldDigests(t, inventory); len(got) != 0 {
		t.Fatalf("one observation reported %v", got)
	}
	b.now = b.now.Add(30 * time.Second)
	got := unheldDigests(t, inventory)
	if strings.Join(got, ",") != "models ,runtime-content "+digestB && strings.Join(got, ",") != "runtime-content "+digestB+",models " {
		t.Fatalf("after the grace: %v", got)
	}
	if out, _ := holds.Release(hold.Hold.ID); out.Outcome != api.ReleaseOutcomeReleased {
		t.Fatalf("release: %+v", out)
	}
	b.now = b.now.Add(time.Second)
	if got := unheldDigests(t, inventory); strings.Contains(strings.Join(got, ","), digestA) {
		t.Fatalf("a fresh release was reported unheld: %v", got)
	}
	b.now = b.now.Add(30 * time.Second)
	if got := unheldDigests(t, inventory); !strings.Contains(strings.Join(got, ","), digestA) || strings.Contains(strings.Join(got, ","), digestC) {
		t.Fatalf("after the release's grace: %v", got)
	}
}

// STO-I8: a host with no declared-hold table still answers unavailable.
func TestUnheldWithoutHoldsTableIsUnavailable(t *testing.T) {
	b := newRemovalBed(t)
	inventory, _, _ := b.caller(t, "app")
	inventory.removal = nil
	if page, _ := inventory.Unheld("", 1); page.Outcome != api.InventoryOutcomeUnavailable {
		t.Fatalf("Unheld: %+v", page)
	}
}

type fakeModels struct {
	objects map[string]StoredModel
	err     error
	removed []string
}

func (f *fakeModels) Name() string { return "oa-models" }
func (f *fakeModels) List(context.Context) ([]StoredModel, error) {
	var out []StoredModel
	for _, o := range f.objects {
		out = append(out, o)
	}
	return out, nil
}
func (f *fakeModels) Observe(_ context.Context, d string) (StoredModel, error) {
	o, ok := f.objects[d]
	if !ok {
		return StoredModel{}, fs.ErrNotExist
	}
	return o, nil
}
func (f *fakeModels) Remove(_ context.Context, d, binding string, ready func() error) (int64, error) {
	if f.err != nil {
		return 0, f.err
	}
	if err := ready(); err != nil {
		return 0, err
	}
	if f.objects[d].Binding != binding {
		return 0, ErrModelChanged
	}
	o := f.objects[d]
	delete(f.objects, d)
	f.removed = append(f.removed, d)
	return o.Bytes, nil
}

// STO-W16: the operator's catalogue lists OA's model files beside committed
// content, and a model's removal runs under its own ticket: the person's
// answer is recorded first, a content ticket opens no model removal, a model
// another app reads by path is held, and changed files void the ticket.
func TestModelRemovalRunsUnderItsOwnTicket(t *testing.T) {
	b := newRemovalBed(t)
	commitFixture(t, b.store, digestA, []byte("abc"))
	binding := strings.Repeat("1", 64)
	b.models.objects[digestB] = StoredModel{Digest: digestB, Bytes: 4 << 30, Modified: b.now, Binding: binding, FileName: "model.gguf"}
	_, remover, _ := b.caller(t, "panel")
	catalogue := removalSource{remover}
	page, err := catalogue.Snapshot("", MaxInventoryPage)
	if err != nil || page.Outcome != api.SourcePageOutcomePage || len(page.Stores) != 2 || len(page.Objects) != 2 ||
		page.Objects[0].Store != "oa-models" || page.Objects[0].Object.Locator != "oa-models/"+digestB+"/model.gguf" || page.Objects[0].Object.Size != 4<<30 {
		t.Fatalf("catalogue %+v %v", page, err)
	}
	verify := func() string {
		t.Helper()
		page, err := catalogue.Verify("oa-models/" + digestB + "/model.gguf")
		if err != nil || page.Outcome != api.SourcePageOutcomePage || len(page.Objects) != 1 {
			t.Fatalf("verify %+v %v", page, err)
		}
		return page.Objects[0].Object.Locator
	}
	ticket := verify()
	b.models.objects[digestB] = StoredModel{Digest: digestB, Bytes: 4 << 30, Modified: b.now, Binding: strings.Repeat("2", 64)}
	if out, _ := remover.Remove(ticket); out.Outcome != api.RemoveOutcomeForbidden || len(b.answered) != 0 {
		t.Fatalf("a changed model was removed: %+v, %v", out, b.answered)
	}
	ticket = verify()
	b.models.err = ErrModelReadByPath
	if out, _ := remover.Remove(ticket); out.Outcome != api.RemoveOutcomeHeld {
		t.Fatalf("a model read by path: %+v", out)
	}
	b.models.err = fmt.Errorf("open: %w", storage.ErrRemovalBusy)
	ticket = verify()
	if out, _ := remover.Remove(ticket); out.Outcome != api.RemoveOutcomeBusy {
		t.Fatalf("a model in use: %+v", out)
	}
	b.models.err = nil
	// A load that takes its lease after the first check keeps every file.
	b.leaseCalls, b.busyOnCall = 0, 2
	ticket = verify()
	if out, _ := remover.Remove(ticket); out.Outcome != api.RemoveOutcomeBusy || len(b.models.removed) != 0 {
		t.Fatalf("a model a lease took after the first check: %+v", out)
	}
	b.busyOnCall = 0
	ticket = verify()
	if out, _ := remover.Remove(ticket); out.Outcome != api.RemoveOutcomeRemoved || len(b.models.removed) != 1 {
		t.Fatalf("removal: %+v", out)
	}
	if len(b.answered) != 4 || b.answered[3] != "oa-models "+digestB {
		t.Fatalf("answers %v", b.answered)
	}
	if out, _ := remover.Remove(ticket); out.Outcome != api.RemoveOutcomeNotFound && out.Outcome != api.RemoveOutcomeForbidden {
		t.Fatalf("a used ticket: %+v", out)
	}
}
