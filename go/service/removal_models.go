package service

import (
	"context"
	"crypto/hmac"
	"errors"
	"io/fs"
	"strings"
	"time"

	storage "github.com/openabstractions/abstraction-storage/go"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
	contentdigest "github.com/openabstractions/abstraction-storage/go/digest"
)

// OA's model store beside the runtime's content (STO-W16). The operator's
// catalogue lists its model files with the bytes they hold on disk, each
// file once, and removes one through the same ticket, answer and lease
// checks as committed content. The store's own owner decides which files
// belong to a model and which app reads one by path.

// StoredModel is one model file of the model store: its decoded digest, the
// bytes its files hold on disk, the newest change to them, Binding, 64 hex
// characters that change whenever any of its files does, and FileName, its file
// name for the person. Plain is the absolute path of its plain file, the
// decoded bytes themselves, and "" when it has none on disk.
type StoredModel struct {
	Digest   string
	Bytes    int64
	Modified time.Time
	Binding  string
	FileName string
	Plain    string
}

// ErrModelReadByPath is a model store's refusal of a model an app reads by
// its path: that app owns the file.
var ErrModelReadByPath = errors.New("storage: an app reads the model file by its path")

// ModelStore is OA's model store as the remover sees it. Observe answers
// fs.ErrNotExist for a model the store does not hold. Remove removes the
// model only while its files still carry binding, checked under the store's
// own lock, and waits for that lock no longer than ctx. Under that lock,
// before any file goes, it runs ready, whose error it returns with nothing
// removed. It answers the bytes
// it freed, or ErrModelReadByPath, ErrModelChanged, storage.ErrRemovalBusy
// for a file another program holds open (with the bytes freed before it),
// or another error.
type ModelStore interface {
	Name() string
	List(context.Context) ([]StoredModel, error)
	Observe(context.Context, string) (StoredModel, error)
	Remove(ctx context.Context, digest, binding string, ready func() error) (int64, error)
}

// ErrModelChanged is a model store's refusal of a removal whose files no
// longer carry the binding the ticket observed. Nothing is removed.
var ErrModelChanged = errors.New("storage: the model file changed since it was checked")

// modelLocator is a model object's locator in the operator's catalogue: the
// store's name, the digest and the file's name for the person, joined by
// slashes. Committed content keeps its digest. A name that does not fit is
// left out.
func modelLocator(store, digest, name string) string {
	locator := store + "/" + digest
	if name != "" && len(name) <= 200 && !strings.ContainsAny(name, "/\\\x00\r\n") {
		locator += "/" + name
	}
	return locator
}

func (r *removal) modelTarget(locator string) (string, bool) {
	m := r.options.Models
	if m == nil || len(locator) > 512 {
		return "", false
	}
	rest, ok := strings.CutPrefix(locator, m.Name()+"/")
	digest, _, _ := strings.Cut(rest, "/")
	return digest, ok && contentdigest.Valid(digest)
}

func validBinding(b string) bool {
	if len(b) != 64 {
		return false
	}
	for _, c := range b {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func (c removalReceiver) issueModelTicket(digest, binding string) (string, error) {
	ticket, err := c.issueTicket(digest, binding)
	if err != nil {
		return "", err
	}
	// The model ticket's seal names its store, so no content ticket opens a
	// model removal and no model ticket a content one.
	body := ticket[:strings.LastIndexByte(ticket, '.')]
	return body + "." + hexMAC(c.removal.signTicket("remove-model\x00"+c.removal.options.Models.Name()+"\x00"+c.ticketScope()+"\x00"+body)), nil
}

func (c removalReceiver) openModelTicket(raw string) (removalTicket, bool) {
	if c.removal.options.Models == nil {
		return removalTicket{}, false
	}
	scope := c.ticketScope()
	ticket, body, mac, ok := parseRemovalTicket(raw)
	r := c.removal
	return ticket, scope != "" && ok && !ticket.expired(r.now()) &&
		hmac.Equal(mac, r.signTicket("remove-model\x00"+r.options.Models.Name()+"\x00"+scope+"\x00"+body))
}

// verifyModel offers one model file for removal: the operator's read
// admission, the file present, and a ticket bound to its files as they are.
func (s removalSource) verifyModel(digest string) (api.SourcePage, error) {
	m := s.removal.options.Models
	switch s.access() {
	case "forbidden":
		return removalSourcePage(api.SourcePageOutcomeForbidden), nil
	case "unavailable":
		return removalSourcePage(api.SourcePageOutcomeUnavailable), nil
	}
	object, err := m.Observe(s.ctx, digest)
	if errors.Is(err, fs.ErrNotExist) {
		page := removalSourcePage(api.SourcePageOutcomePage)
		page.Stores = append(page.Stores, s.modelStore())
		page.Complete = true
		return page, nil
	}
	if err != nil || object.Digest != digest || !validBinding(object.Binding) || s.removal.options.InlineAnswer == nil {
		return removalSourcePage(api.SourcePageOutcomeUnavailable), nil
	}
	ticket, err := s.issueModelTicket(digest, object.Binding)
	if err != nil {
		return removalSourcePage(api.SourcePageOutcomeUnavailable), err
	}
	page := removalSourcePage(api.SourcePageOutcomePage)
	page.Stores = append(page.Stores, s.modelStore())
	o := removalSourceObject(m.Name(), digest, object.Bytes, object.Modified)
	o.Object.Locator = ticket
	page.Objects = append(page.Objects, o)
	page.Complete = true
	return page, nil
}

func (s removalSource) modelStore() api.Store {
	m := s.removal.options.Models
	return api.Store{Name: m.Name(), Program: "openabstractions", Locator: m.Name(), Rule: "OA's model files",
		Present: true, Errors: []api.StoreError{}, Placement: api.PlacementLocal}
}

// removeModel removes one model file under its ticket: the operator's
// removal right on the model store, the files unchanged since the ticket,
// no lease on the model, and the person's answer recorded before any file
// goes.
func (c removalReceiver) removeModel(ticket removalTicket) (api.RemoveResult, error) {
	if result, done := c.answerModelRemoval(ticket); done {
		return result, nil
	}
	// A read of the file's archive copy waits on this removal's end.
	defer c.removal.events.changed(ticket.digest)
	result, _ := c.finishModelRemoval(c.ctx, ticket, nil)
	return result, nil
}

func modelRemovalResult(outcome api.RemoveOutcome) api.RemoveResult {
	return api.RemoveResult{Outcome: outcome, Holders: []api.Holder{}}
}

// modelRemovalOutcome is the result of a model removal step's error.
func modelRemovalOutcome(err error, store string) api.RemoveResult {
	switch {
	case errors.Is(err, ErrModelChanged), errors.Is(err, ErrInlineRemovalRefused):
		return modelRemovalResult(api.RemoveOutcomeForbidden)
	case errors.Is(err, ErrModelReadByPath):
		return api.RemoveResult{Outcome: api.RemoveOutcomeHeld, Holders: []api.Holder{{EstablishedBy: store}}}
	case errors.Is(err, storage.ErrRemovalBusy):
		return modelRemovalResult(api.RemoveOutcomeBusy)
	case errors.Is(err, fs.ErrNotExist):
		return modelRemovalResult(api.RemoveOutcomeNotFound)
	}
	return modelRemovalResult(api.RemoveOutcomeUnavailable)
}

// answerModelRemoval admits a model removal under its ticket and records
// the person's answer. done is true when the result ends the removal; the
// answered removal goes on in finishModelRemoval.
func (c removalReceiver) answerModelRemoval(ticket removalTicket) (api.RemoveResult, bool) {
	r := c.removal
	m := r.options.Models
	resource := "store:" + m.Name()
	for _, scope := range []string{RemovalAccount, resource} {
		if status := decide(c.ctx, c.scope, r.options.Gate, c.peer, scope); status != "" {
			return modelRemovalResult(removalGateOutcome(status)), true
		}
	}
	object, err := m.Observe(c.ctx, ticket.digest)
	if errors.Is(err, fs.ErrNotExist) {
		return modelRemovalResult(api.RemoveOutcomeNotFound), true
	}
	if err != nil {
		return modelRemovalResult(api.RemoveOutcomeUnavailable), true
	}
	if object.Binding != ticket.observation || ticket.expired(r.now()) {
		return modelRemovalResult(api.RemoveOutcomeForbidden), true
	}
	// A model a lease holds is in use. The lease book is consulted, not held:
	// a model file's removal waits on the store's own lock and its path
	// readers, and no lease of any other model waits on that. A load that
	// starts after this check finds its files gone or held by the removal.
	if err := r.options.WithoutLease(c.ctx, ticket.digest, func() error { return nil }); err != nil {
		if errors.Is(err, storage.ErrRemovalBusy) {
			return modelRemovalResult(api.RemoveOutcomeBusy), true
		}
		return modelRemovalResult(api.RemoveOutcomeUnavailable), true
	}
	if ticket.expired(r.now()) {
		return modelRemovalResult(api.RemoveOutcomeForbidden), true
	}
	if err := r.options.InlineAnswer(c.ctx, c.peer, m.Name(), ticket.digest, ticket.observation, ticket.occurrence, object.Bytes); err != nil {
		return modelRemovalOutcome(err, m.Name()), true
	}
	for _, scope := range []string{RemovalAccount, resource} {
		if decide(c.ctx, c.scope, r.options.Gate, c.peer, scope) != "" {
			return modelRemovalResult(api.RemoveOutcomeForbidden), true
		}
	}
	return api.RemoveResult{}, false
}

// finishModelRemoval removes an answered model's files within ctx. Under
// the store's lock, right before any file goes, the lease book is asked
// again and then ready, when set, runs. A failed ready removes nothing; its
// error is returned beside a forbidden result.
func (c removalReceiver) finishModelRemoval(ctx context.Context, ticket removalTicket, ready func() error) (api.RemoveResult, error) {
	r := c.removal
	m := r.options.Models
	var unmet error
	freed, err := m.Remove(ctx, ticket.digest, ticket.observation, func() error {
		// A load that began since the first check holds the lease.
		if err := r.options.WithoutLease(ctx, ticket.digest, func() error { return nil }); err != nil {
			return err
		}
		if ready != nil {
			unmet = ready()
		}
		return unmet
	})
	switch {
	case err == nil:
	case unmet != nil:
		return modelRemovalResult(api.RemoveOutcomeForbidden), unmet
	default:
		return modelRemovalOutcome(err, m.Name()), nil
	}
	if r.options.CompleteInline != nil {
		ctx, cancel := completionContext(ctx)
		defer cancel()
		if err := r.options.CompleteInline(ctx, ticket.occurrence); err != nil {
			return modelRemovalResult(api.RemoveOutcomeUnavailable), nil
		}
	}
	if r.options.Removed != nil {
		r.options.Removed(ticket.digest, freed)
	}
	return modelRemovalResult(api.RemoveOutcomeRemoved), nil
}
