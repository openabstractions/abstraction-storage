package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"sync"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
	contentdigest "github.com/openabstractions/abstraction-storage/go/digest"
)

// Keeping a model file in the download archive (ruling m-2,
// decisions/RULING-2026-12-05-big-batch.md section 2, on
// decisions/PROPOSED-m2-nas-keep.md). This private Panel protocol shares
// the bound Storage endpoint with OA/storage-archive-restore@1. The Storage
// page reads whether the archive holds one of OA's model files, asks for a
// verified copy there, and removes the PC's copy once the copy is verified.
// Reading removes nothing and asks nothing: the operator's read admission
// decides it, as for listing removal candidates (STO-W16). Copying writes
// to the person's archive: the keeper admits it as archive restore admits
// its Panel. Removing goes through the model removal ticket, rights, lease
// check and the person's answer of an ordinary Remove. After that answer
// the keeper hashes the archive copy in full; under the model store's lock
// the copy must still be the occurrence that hash read. The hash can
// outlast the call: the removal goes on for the component's lifetime and a
// read of the file answers its outcome. Storage names no archive folder:
// the runtime's ArchiveKeeper is the download archive (DL-R44), and a
// NAS-side service could be another keeper.
const archiveKeepFrame = "OA/storage-archive-keep@1\n"

// ArchiveKeep actions.
const (
	ArchiveKeepRead   = "read"
	ArchiveKeepCopy   = "copy"
	ArchiveKeepRemove = "remove"
)

// ArchiveKeepVerifying is the outcome of a removal whose archive copy is
// being hashed, and a read's Removal while it is.
const ArchiveKeepVerifying = "verifying"

// ArchiveKeepRequest is one Storage page call. Read and copy name the model
// file by Digest; read with Seen, a state's Token, waits until the state
// changes, the file's removal ends, or the call's deadline nears. Remove
// names the model's removal ticket in Target.
type ArchiveKeepRequest struct {
	Action string `json:"action"`
	Digest string `json:"digest,omitempty"`
	Target string `json:"target,omitempty"`
	Seen   string `json:"seen,omitempty"`
}

// ArchiveKeepReply answers a request. Outcome is "answered" for read and
// copy; for remove it is verifying, or a RemoveOutcome name or "not_kept"
// for a removal that ended before the hash. A refused call answers
// forbidden, invalid, not_found, unavailable or unsupported. State is the
// keeper's state name, with Done and Total for a copy or hash in progress,
// and Token the value a later read passes as Seen to wait for a change.
// Removal, on a read, is verifying while the file's removal runs, and then
// once its outcome: a RemoveOutcome name, or "not_kept" when the archive
// copy was not the file, with the Holders of a held file.
type ArchiveKeepReply struct {
	Outcome string   `json:"outcome"`
	State   string   `json:"state,omitempty"`
	Token   string   `json:"token,omitempty"`
	Done    int64    `json:"done,omitempty"`
	Total   int64    `json:"total,omitempty"`
	Holders []string `json:"holders,omitempty"`
	Removal string   `json:"removal,omitempty"`
}

// ArchiveKeepState is a keeper's state of one file's archive copy.
type ArchiveKeepState struct {
	State string
	Token string
	Done  int64
	Total int64
}

// ErrArchiveNotKept is a keeper's refusal of a removal whose archive copy
// is not the file.
var ErrArchiveNotKept = errors.New("storage: the archive holds no verified copy")

// ErrArchiveKeepForbidden is a keeper's refusal of a caller.
var ErrArchiveKeepForbidden = errors.New("storage: only the Panel keeps files in the archive")

// ArchiveKeeper keeps OA's model files in the person's archive. State reads
// a file's copy, waiting while its Token equals seen. Copy admits peer and
// actor and starts or resumes a verified copy; it refuses others with
// ErrArchiveKeepForbidden. Prove reads the archive copy in full and answers
// nil when its bytes are the file's; same then answers nil while the copy
// is still the occurrence that read, from the archive alone, without
// reading the model store, for use under the model store's lock. Both
// refuse a copy that is not the file with an error wrapping
// ErrArchiveNotKept. Missing model files answer fs.ErrNotExist.
type ArchiveKeeper interface {
	State(ctx context.Context, digest, seen string) (ArchiveKeepState, error)
	Copy(ctx context.Context, peer *identity.Peer, actor ArchiveActor, digest string) (ArchiveKeepState, error)
	Prove(ctx context.Context, digest string) (same func(context.Context) error, err error)
}

// ArchiveKeep sends one request on the bound Storage endpoint.
func ArchiveKeep(ctx context.Context, transport listen.FrameClient, request ArchiveKeepRequest) (ArchiveKeepReply, error) {
	raw, err := json.Marshal(request)
	if err != nil {
		return ArchiveKeepReply{}, err
	}
	reply, err := transport.ExchangeFrameContext(ctx, append([]byte(archiveKeepFrame), raw...))
	if err != nil {
		return ArchiveKeepReply{}, err
	}
	var result ArchiveKeepReply
	err = json.Unmarshal(reply, &result)
	return result, err
}

// archiveKeepReplyMargin is the part of a waiting read's deadline kept for
// sending its answer.
const archiveKeepReplyMargin = 2 * time.Second

// archiveKeep serves one call. spawn runs work the call starts for the
// component's lifetime, whose end cancels life.
func (h *Component) archiveKeep(call *listen.FramedCall, ctx context.Context, spawn func(func())) ([]byte, bool) {
	payload, ok := bytes.CutPrefix(call.Frame, []byte(archiveKeepFrame))
	if !ok {
		return nil, false
	}
	var request ArchiveKeepRequest
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if len(payload) > 1024 || decoder.Decode(&request) != nil || !errors.Is(decoder.Decode(new(any)), io.EOF) {
		return archiveKeepAnswer(ArchiveKeepReply{Outcome: "invalid"}), true
	}
	peer, err := call.Peer()
	if err != nil {
		return archiveKeepAnswer(ArchiveKeepReply{Outcome: "forbidden"}), true
	}
	h.lifecycle.Lock()
	writers, removals := h.writers, h.removals
	h.lifecycle.Unlock()
	if removals == nil || removals.options.Models == nil || removals.options.ArchiveKeep == nil {
		return archiveKeepAnswer(ArchiveKeepReply{Outcome: "unsupported"}), true
	}
	binding := receivingNativeBinding(peer, h.owner)
	if binding == nil {
		return archiveKeepAnswer(ArchiveKeepReply{Outcome: "forbidden"}), true
	}
	ctx = context.WithValue(ctx, nativeBindingKey{}, binding)
	receiver := removalReceiver{removal: removals, registry: h.registry, writers: writers, scope: binding.owner.scope(), peer: peer, ctx: ctx}
	keep := archiveKeepCall{receiver, ArchiveActor(binding.owner), h.ctx, spawn}
	return archiveKeepAnswer(keep.serve(request)), true
}

func archiveKeepAnswer(reply ArchiveKeepReply) []byte {
	raw, _ := json.Marshal(reply)
	return raw
}

type archiveKeepCall struct {
	removalReceiver
	actor ArchiveActor
	life  context.Context
	spawn func(func())
}

func (c archiveKeepCall) serve(request ArchiveKeepRequest) ArchiveKeepReply {
	r := c.removal
	m, keeper := r.options.Models, r.options.ArchiveKeep
	switch request.Action {
	case ArchiveKeepCopy:
		if !contentdigest.Valid(request.Digest) || request.Target != "" || request.Seen != "" {
			return ArchiveKeepReply{Outcome: "invalid"}
		}
		state, err := keeper.Copy(c.ctx, c.peer, c.actor, request.Digest)
		switch {
		case errors.Is(err, ErrArchiveKeepForbidden):
			return ArchiveKeepReply{Outcome: "forbidden"}
		case errors.Is(err, fs.ErrNotExist):
			return ArchiveKeepReply{Outcome: "not_found"}
		case err != nil:
			return ArchiveKeepReply{Outcome: "unavailable"}
		}
		return ArchiveKeepReply{Outcome: "answered", State: state.State, Token: state.Token, Done: state.Done, Total: state.Total}
	case ArchiveKeepRead:
		if !contentdigest.Valid(request.Digest) || request.Target != "" || len(request.Seen) > 64 {
			return ArchiveKeepReply{Outcome: "invalid"}
		}
		read := r.options.Read
		if read == nil {
			read = r.options.Gate
		}
		for _, scope := range []string{RemovalAccount, "store:" + m.Name()} {
			if status := decide(c.ctx, c.scope, read, c.peer, scope); status != "" {
				return ArchiveKeepReply{Outcome: status}
			}
		}
		changed := r.events.next(request.Digest)
		if ended, _ := r.events.removal(request.Digest, r.now()); ended != nil {
			return *ended
		}
		if _, err := m.Observe(c.ctx, request.Digest); err != nil {
			// A removal that took the file answers once it ends.
			if ended := c.removalEnd(request.Digest); ended != nil {
				return *ended
			}
			if errors.Is(err, fs.ErrNotExist) {
				return ArchiveKeepReply{Outcome: "not_found"}
			}
			return ArchiveKeepReply{Outcome: "unavailable"}
		}
		// The read waits on the archive's events and on this file's
		// removal ending, within the caller's deadline.
		wait, cancel := context.WithCancel(c.ctx)
		defer cancel()
		if deadline, ok := c.ctx.Deadline(); ok && request.Seen != "" {
			wait, cancel = context.WithDeadline(wait, deadline.Add(-archiveKeepReplyMargin))
			defer cancel()
		}
		go func() {
			select {
			case <-changed:
				cancel()
			case <-wait.Done():
			}
		}()
		state, err := keeper.State(wait, request.Digest, request.Seen)
		ended, removal := r.events.removal(request.Digest, r.now())
		if ended != nil {
			return *ended
		}
		if err != nil {
			// The removal can take the file between the two reads.
			if ended := c.removalEnd(request.Digest); ended != nil {
				return *ended
			}
			return ArchiveKeepReply{Outcome: "unavailable"}
		}
		return ArchiveKeepReply{Outcome: "answered", State: state.State, Token: state.Token, Done: state.Done, Total: state.Total, Removal: removal}
	case ArchiveKeepRemove:
		if request.Digest != "" || request.Seen != "" {
			return ArchiveKeepReply{Outcome: "invalid"}
		}
		ticket, ok := c.openModelTicket(request.Target)
		if !ok {
			return ArchiveKeepReply{Outcome: "forbidden"}
		}
		if !r.events.start(ticket.digest) {
			return ArchiveKeepReply{Outcome: ArchiveKeepVerifying}
		}
		if result, done := c.answerModelRemoval(ticket); done {
			r.events.drop(ticket.digest)
			return archiveKeepRemoved(result, nil)
		}
		// The person answered. The hash reads the whole archive copy, which
		// can outlast this call; it ends with the component.
		ctx, cancel := context.WithCancel(context.WithoutCancel(c.ctx))
		stop := context.AfterFunc(c.life, cancel)
		c.spawn(func() {
			defer cancel()
			defer stop()
			reply := c.proveAndRemove(ctx, ticket)
			r.events.end(ticket.digest, reply, r.now())
		})
		return ArchiveKeepReply{Outcome: ArchiveKeepVerifying}
	}
	return ArchiveKeepReply{Outcome: "invalid"}
}

// removalEnd waits within the call for the digest's running removal and
// takes its outcome; nil when none runs or the call ends first.
func (c archiveKeepCall) removalEnd(digest string) *ArchiveKeepReply {
	r := c.removal
	for {
		changed := r.events.next(digest)
		ended, removal := r.events.removal(digest, r.now())
		if ended != nil || removal == "" {
			return ended
		}
		select {
		case <-changed:
		case <-c.ctx.Done():
			return nil
		}
	}
}

// proveAndRemove removes an answered model file once its archive copy
// proves to be the file, and while that copy is still the occurrence the
// proof read.
func (c archiveKeepCall) proveAndRemove(ctx context.Context, ticket removalTicket) ArchiveKeepReply {
	same, err := c.removal.options.ArchiveKeep.Prove(ctx, ticket.digest)
	if err != nil {
		return archiveKeepRemoved(modelRemovalResult(api.RemoveOutcomeForbidden), err)
	}
	return archiveKeepRemoved(c.finishModelRemoval(ctx, ticket, func() error { return same(ctx) }))
}

func archiveKeepRemoved(result api.RemoveResult, unmet error) ArchiveKeepReply {
	switch {
	case errors.Is(unmet, ErrArchiveNotKept):
		return ArchiveKeepReply{Outcome: "not_kept"}
	case errors.Is(unmet, fs.ErrNotExist):
		return ArchiveKeepReply{Outcome: api.RemoveOutcomeNotFound.String()}
	case unmet != nil:
		return ArchiveKeepReply{Outcome: api.RemoveOutcomeUnavailable.String()}
	}
	reply := ArchiveKeepReply{Outcome: result.Outcome.String()}
	for _, holder := range result.Holders {
		if holder.Program != "" {
			reply.Holders = append(reply.Holders, holder.Program)
		}
	}
	return reply
}

// modelEvents wakes reads of a model file when its removal ends, and keeps
// archive removals in progress and their outcomes until a read takes them.
type modelEvents struct {
	mu    sync.Mutex
	wakes map[string]chan struct{}
	runs  map[string]*keepRun
}

type keepRun struct {
	ended bool
	reply ArchiveKeepReply
	at    time.Time
}

// next is closed at the digest's next change.
func (e *modelEvents) next(digest string) <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.wakes == nil {
		e.wakes = make(map[string]chan struct{})
	}
	ch := e.wakes[digest]
	if ch == nil {
		ch = make(chan struct{})
		e.wakes[digest] = ch
	}
	return ch
}

func (e *modelEvents) changed(digest string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.changedLocked(digest)
}

func (e *modelEvents) changedLocked(digest string) {
	if ch := e.wakes[digest]; ch != nil {
		close(ch)
		delete(e.wakes, digest)
	}
}

// start begins the digest's archive removal; false while one runs.
func (e *modelEvents) start(digest string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.runs == nil {
		e.runs = make(map[string]*keepRun)
	}
	if run := e.runs[digest]; run != nil && !run.ended {
		return false
	}
	e.runs[digest] = &keepRun{}
	return true
}

// drop forgets a removal that ended in its call.
func (e *modelEvents) drop(digest string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.runs, digest)
}

func (e *modelEvents) end(digest string, reply ArchiveKeepReply, at time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if run := e.runs[digest]; run != nil {
		run.ended, run.reply, run.at = true, reply, at
	}
	e.changedLocked(digest)
}

// removal is the digest's archive removal: the read's answer of an ended
// one, which it takes, or ArchiveKeepVerifying while one runs. An outcome
// no read took within a removal ticket's lifetime is dropped.
func (e *modelEvents) removal(digest string, now time.Time) (*ArchiveKeepReply, string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	run := e.runs[digest]
	switch {
	case run == nil:
		return nil, ""
	case !run.ended:
		return nil, ArchiveKeepVerifying
	}
	delete(e.runs, digest)
	if now.Sub(run.at) >= removalTicketLifetime {
		return nil, ""
	}
	return &ArchiveKeepReply{Outcome: "answered", Removal: run.reply.Outcome, Holders: run.reply.Holders}, ""
}
