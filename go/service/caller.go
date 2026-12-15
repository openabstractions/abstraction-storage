package service

import (
	"context"
	"errors"
	goruntime "runtime"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/remote"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
)

// Caller names whom a storage call acts for. Subject is the account and
// program the call acts for. Peer is the proven local process and is nil for
// a caller without one, such as a paired key, whose Subject the host proved
// by other means.
type Caller struct {
	Subject identity.Subject
	Peer    *identity.Peer
}

// pairedBinding is the storage identity of a caller without a local process:
// the owner's account and a remote subject program. Its scope is the native
// scope of that subject; a local program never starts with remote:, so no
// local scope equals it. It has no legacy scope. The account kind is the
// owner's own, as the service reads its account.
func pairedBinding(subject identity.Subject, owner string) *nativeBinding {
	if subject.Account == "" || subject.Account != owner || !remote.ValidSubjectProgram(subject.Program) {
		return nil
	}
	kind := "posix"
	if goruntime.GOOS == "windows" {
		kind = "windows"
	}
	native := nativeOwner{kind, subject.Account, subject.Program, subject.Program}
	if !native.valid(native.scope()) {
		return nil
	}
	return &nativeBinding{owner: native}
}

// ServicesFor serves caller. A caller with a Peer gets every service the
// component has, decided as Services decides them. A caller without a Peer
// gets the content reader and writer only, for its Subject's own scope; the
// disk floor, the per-app budget and the request records apply to it as to a
// local app. The host cancels ctx after replying, as for Services. ctx must
// not be nil.
func (h *Component) ServicesFor(ctx context.Context, caller Caller) []api.ServedService {
	active, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(h.ctx, cancel)
	context.AfterFunc(active, func() { stop() })
	if caller.Peer != nil {
		return h.servicesFor(active, caller, nil)
	}
	scope := ""
	if binding := pairedBinding(caller.Subject, h.owner); binding != nil {
		scope = binding.owner.scope()
		active = context.WithValue(active, nativeBindingKey{}, binding)
	}
	h.lifecycle.Lock()
	writers := h.writers
	h.lifecycle.Unlock()
	services := []api.ServedService{&api.ContentReaderDispatcher{Handler: receiver{registry: h.registry, scope: scope, ctx: active}}}
	if writers != nil {
		services = append(services, &api.ContentWriterDispatcher{Handler: writeReceiver{writers: writers, scope: scope, ctx: active}})
	}
	return services
}

// callerOf names the caller a receiver serves: its proven Peer, and the
// subject of the native binding the call was served for.
func callerOf(ctx context.Context, peer *identity.Peer) Caller {
	caller := Caller{Peer: peer}
	if binding := nativeBindingOf(ctx); binding != nil {
		caller.Subject = identity.Subject{AccountKind: binding.owner.AccountKind, Account: binding.owner.Account, Program: binding.owner.Program}
	}
	return caller
}

// callerPolicy authorizes content for a named caller, as Policy does for a
// Peer. A callback that needs a local process reads caller.Peer, which is nil
// for a caller without one.
type callerPolicy func(ctx context.Context, caller Caller, digest string) error

// CallerHooks are the reader and writer callbacks for a named caller: the
// read and write policies, the staging of an upload admitted on proof of its
// bytes, the room a staging profile frees, and the profile's own objects
// Missing answers for. Each takes the caller as a parameter.
type CallerHooks struct {
	Read    callerPolicy
	Write   callerPolicy
	Staging func(ctx context.Context, caller Caller, digest string, size int64) Staging
	Room    func(ctx context.Context, caller Caller, need int64)
	Present func(ctx context.Context, caller Caller, digest string) (present, admitted bool)
}

// EnableCallers decides reader and writer calls through hooks in place of
// the Policy, StagingFor, RoomMaker and PresentFor values. Configure it once,
// after EnableWriter, EnableStaging, EnableRoom and EnableSources, and before
// Serve. Read is required; Write, Staging and Room need the writer, and Room
// needs Staging.
func (h *Component) EnableCallers(hooks CallerHooks) error {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()
	writer := hooks.Write != nil || hooks.Staging != nil || hooks.Room != nil
	if h.serving || h.ctx.Err() != nil || hooks.Read == nil || h.registry.hooks.Read != nil ||
		writer && h.writers == nil || hooks.Room != nil && hooks.Staging == nil {
		return errors.New("storage: configure caller hooks once, after the writer and before Serve")
	}
	h.registry.hooks = CallerHooks{Read: hooks.Read, Present: hooks.Present}
	if h.writers != nil {
		h.writers.hooks = CallerHooks{Write: hooks.Write, Staging: hooks.Staging, Room: hooks.Room}
	}
	return nil
}

// presentFor is Missing's answer for the profile's own objects, nil when no
// profile keeps its own objects.
func (r *registry) presentFor(caller Caller) PresentFor {
	if r.hooks.Present != nil {
		return func(ctx context.Context, _ *identity.Peer, digest string) (bool, bool) {
			return r.hooks.Present(ctx, caller, digest)
		}
	}
	return r.present
}

func (w *writers) stagingFor(ctx context.Context, caller Caller, digest string, size int64) Staging {
	if w.hooks.Staging != nil {
		return w.hooks.Staging(ctx, caller, digest, size)
	}
	return w.staging(ctx, caller.Peer, digest, size)
}

func (w *writers) roomFor(ctx context.Context, caller Caller, need int64) {
	if w.hooks.Room != nil {
		w.hooks.Room(ctx, caller, need)
		return
	}
	w.room(ctx, caller.Peer, need)
}
