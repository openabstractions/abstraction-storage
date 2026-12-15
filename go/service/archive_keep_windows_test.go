package service

import (
	"context"
	"io/fs"
	"testing"

	identity "github.com/openabstractions/abstraction-identity"
)

// goneModels loses its file to the removal between a read's two looks:
// observe runs as the store answers that the file is gone.
type goneModels struct {
	*fakeModels
	observe func()
}

func (m goneModels) Observe(context.Context, string) (StoredModel, error) {
	m.observe()
	return StoredModel{}, fs.ErrNotExist
}

// goneKeeper is a keeper whose file goes as its state is read.
type goneKeeper struct{ state func() }

func (k goneKeeper) State(context.Context, string, string) (ArchiveKeepState, error) {
	k.state()
	return ArchiveKeepState{}, fs.ErrNotExist
}
func (goneKeeper) Copy(context.Context, *identity.Peer, ArchiveActor, string) (ArchiveKeepState, error) {
	return ArchiveKeepState{}, fs.ErrNotExist
}
func (goneKeeper) Prove(context.Context, string) (func(context.Context) error, error) {
	return nil, fs.ErrNotExist
}

// The page's read takes the outcome of a removal that ends while the read
// finds the file gone, whichever of its two looks finds that.
func TestAReadTakesTheOutcomeOfARemovalThatEndsUnderIt(t *testing.T) {
	for _, look := range []string{"store", "archive"} {
		t.Run(look, func(t *testing.T) {
			b := newRemovalBed(t)
			_, remover, _ := b.caller(t, "panel")
			events := &b.component.removals.events
			end := func() { events.end(digestB, ArchiveKeepReply{Outcome: "removed"}, b.now) }
			b.models.objects[digestB] = StoredModel{Digest: digestB}
			if look == "store" {
				b.component.removals.options.Models = goneModels{b.models, end}
			}
			// The state's read fails first and the removal ends after it.
			b.component.removals.options.ArchiveKeep = goneKeeper{func() { go end() }}
			if !events.start(digestB) {
				t.Fatal("a removal already runs")
			}
			call := archiveKeepCall{removalReceiver: remover}
			if got := call.serve(ArchiveKeepRequest{Action: ArchiveKeepRead, Digest: digestB}); got.Outcome != "answered" || got.Removal != "removed" {
				t.Fatalf("the read lost the removal's outcome: %+v", got)
			}
		})
	}
}
