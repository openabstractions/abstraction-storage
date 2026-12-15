package service

import (
	"context"
	"errors"
	"testing"

	identity "github.com/openabstractions/abstraction-identity"
	storage "github.com/openabstractions/abstraction-storage/go"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
)

// operatorBed is a component whose content.read refuses every digest, with
// the inventory and operator@1 enabled over one source holding a hashed
// record.
type operatorBed struct {
	component *Component
	source    *fakeSource
	asked     []string
}

func newOperatorBed(t *testing.T, operatorGate Policy) *operatorBed {
	t.Helper()
	store, err := storage.NewContentStore("runtime-content", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := &operatorBed{}
	read := func(_ context.Context, _ *identity.Peer, resource string) error {
		b.asked = append(b.asked, "content.read "+resource)
		return errors.New("no content.read")
	}
	component, err := NewComponent(store, read)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { component.Close() })
	held := namedManifest("models", "m1", "a/one.gguf", digestA)
	held.Manifest.Entries[0].Evidence = api.EvidenceHashed
	page := sourcePage([]api.Store{{Name: "models", Program: "ollama", Locator: "opaque:models", Rule: "a default location", Present: true, Errors: []api.StoreError{}, Placement: api.PlacementLocal}}, []api.ManifestHolders{held}, nil, nil, "")
	b.source = &fakeSource{pages: []api.SourcePage{page}, verify: page}
	sources := func(context.Context) []DesignatedSource {
		return []DesignatedSource{{Program: "inventoryd", Stores: []string{"models"}, Reader: b.source}}
	}
	if err := component.EnableInventory(permit, sources); err != nil {
		t.Fatal(err)
	}
	if err := component.EnableOperator(operatorGate); err != nil {
		t.Fatal(err)
	}
	b.component = component
	return b
}

func (b *operatorBed) receivers() (inventory, operator inventoryReceiver, reader receiver) {
	ctx := context.Background()
	inventory = inventoryReceiver{inventory: b.component.inventory, scope: "test-scope", ctx: ctx}
	operator = inventory
	operator.operator = true
	return inventory, operator, receiver{registry: b.component.registry, scope: "test-scope", ctx: ctx}
}

// A holder of operator.read without content.read sees the hashed record
// through every operator@1 read, inventory@1 still omits it, and its bytes
// stay refused. A caller without operator.read is refused and asked nothing.
func TestOperatorReadsEveryRecordAndNoBytes(t *testing.T) {
	var gateAsked []string
	gate := func(_ context.Context, _ *identity.Peer, resource string) error {
		gateAsked = append(gateAsked, resource)
		return nil
	}
	b := newOperatorBed(t, gate)
	inventory, operator, reader := b.receivers()

	for name, page := range map[string]api.InventoryPage{
		"List":      must(operator.List("", 8)),
		"ListStore": must(operator.ListStore("models", "", 8)),
		"Find":      must(operator.Find(digestA)),
		"Holders":   must(operator.Holders("m1")),
	} {
		if page.Outcome != api.InventoryOutcomePage || len(page.Manifests) != 1 || page.Manifests[0].Manifest.ID != "m1" {
			t.Fatalf("operator@1 %s: %+v", name, page)
		}
	}
	for _, resource := range gateAsked {
		if resource != OperatorResource {
			t.Fatalf("operator@1 decided %q", resource)
		}
	}
	if got := must(inventory.List("", 8)); got.Outcome != api.InventoryOutcomePage || len(got.Manifests) != 0 {
		t.Fatalf("inventory@1 showed a record its caller may not read: %+v", got)
	}
	if opened, err := reader.Open(digestA); err != nil || opened.Outcome != api.OpenOutcomeForbidden {
		t.Fatalf("content-reader Open with operator.read alone: %+v %v", opened, err)
	}

	// Unheld answers from the same unfiltered composition, gated alike.
	unheld := must(operator.Unheld("", 8))
	if unheld.Outcome == api.InventoryOutcomeForbidden {
		t.Fatalf("operator@1 Unheld refused a holder of operator.read: %+v", unheld)
	}

	refused := newOperatorBed(t, func(context.Context, *identity.Peer, string) error { return errors.New("no operator.read") })
	_, other, _ := refused.receivers()
	for name, page := range map[string]api.InventoryPage{
		"List":      must(other.List("", 8)),
		"ListStore": must(other.ListStore("models", "", 8)),
		"Find":      must(other.Find(digestA)),
		"Holders":   must(other.Holders("m1")),
		"Unheld":    must(other.Unheld("", 8)),
	} {
		if page.Outcome != api.InventoryOutcomeForbidden || len(page.Manifests) != 0 {
			t.Fatalf("operator@1 %s without operator.read: %+v", name, page)
		}
	}
	if len(refused.source.requests) != 0 || len(refused.asked) != 0 {
		t.Fatalf("a refused operator call read a source or asked: %v %v", refused.source.requests, refused.asked)
	}
}

// A continuation belongs to the service that froze it.
func TestOperatorContinuationStaysInItsService(t *testing.T) {
	b := newOperatorBed(t, permit)
	extra := namedManifest("models", "m2", "b/two.gguf")
	b.source.pages[0].Manifests = append(b.source.pages[0].Manifests, extra)
	inventory, operator, _ := b.receivers()
	// inventory@1 sees only m2; one record per page still leaves a page for
	// the operator, which sees both.
	b.source.pages[0].Manifests = append(b.source.pages[0].Manifests, namedManifest("models", "m3", "c/three.gguf"))

	fromOperator := must(operator.List("", 1))
	fromInventory := must(inventory.List("", 1))
	if fromOperator.Continuation == "" || fromInventory.Continuation == "" {
		t.Fatalf("expected continuations: %+v %+v", fromOperator, fromInventory)
	}
	if got := must(inventory.List(fromOperator.Continuation, 1)); got.Outcome != api.InventoryOutcomeForbidden {
		t.Fatalf("inventory@1 paged operator@1's composition: %+v", got)
	}
	if got := must(operator.List(fromInventory.Continuation, 1)); got.Outcome != api.InventoryOutcomeForbidden {
		t.Fatalf("operator@1 paged inventory@1's composition: %+v", got)
	}
}
