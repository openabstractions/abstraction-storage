// Package service adapts explicitly configured storage providers to shared IPC.
package service

import (
	"context"
	"encoding/json"
	"errors"
	casapi "github.com/openabstractions/abstraction-cas/go/api"
	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
	storage "github.com/openabstractions/abstraction-storage/go"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
	"os/user"
	"path/filepath"
	"sync"
	"time"
)

const MaxFrameBytes = 1 << 20

type Host struct {
	*Component
	listener  listen.Listener
	once      sync.Once
	workers   sync.WaitGroup
	slots     listen.CallAdmission
	OnStopped func()
}

// Component owns storage policy, handles, uploads, and optional profiles for
// one provider lifetime. A caller may serve its dispatchers on an existing
// authenticated framed endpoint.
type Component struct {
	registry  *registry
	writers   *writers
	changes   *changeJournal
	inventory *inventory
	removals  *removal
	interval  time.Duration
	expiry    *expiry
	owner     string
	ctx       context.Context
	cancel    context.CancelFunc
	once      sync.Once
	lifecycle sync.Mutex
	serving   bool
	stopStart func() bool
	workers   sync.WaitGroup
	OnError   func(error)
}

// Listen owns no Store configuration. Policy is mandatory and never replaced by
// a same-account blanket grant. Configure callbacks before Serve.
func Listen(endpoint string, store storage.Store, policy Policy) (*Host, error) {
	component, e := NewComponent(store, policy)
	if e != nil {
		return nil, e
	}
	l, e := listen.ListenFramed(endpoint, listen.Program)
	if e != nil {
		component.Close()
		return nil, e
	}
	return &Host{Component: component, listener: listen.Sessions(l, listen.SessionOptions{MaxSessions: 32}), slots: listen.NewCallAdmission(32)}, nil
}

// NewComponent requires an explicit store and read policy. The principal is
// captured from the service account and checked against every framed peer.
func NewComponent(store storage.Store, policy Policy) (*Component, error) {
	if store == nil || policy == nil {
		return nil, errors.New("storage: explicit store and content policy required")
	}
	owner, e := user.Current()
	if e != nil {
		return nil, e
	}
	if owner.Uid == "" {
		return nil, errors.New("storage: service principal unavailable")
	}
	ctx, cancel := context.WithCancel(context.Background())
	registry, expiry := newRegistry(store, policy), newExpiry()
	registry.expiry = expiry
	return &Component{registry: registry, expiry: expiry, owner: owner.Uid, ctx: ctx, cancel: cancel}, nil
}
func (h *Host) Close() error {
	var e error
	h.once.Do(func() {
		e = h.listener.Close()
		h.Component.Close()
	})
	return e
}

// Context ends when the component closes.
func (c *Component) Context() context.Context { return c.ctx }

// Close stops admission and closes retained handles and staging files.
func (c *Component) Close() error {
	c.once.Do(func() {
		c.cancel()
		c.registry.close()
		c.lifecycle.Lock()
		writers, changes, composed := c.writers, c.changes, c.inventory
		stopStart := c.stopStart
		c.lifecycle.Unlock()
		if stopStart != nil {
			stopStart()
		}
		if writers != nil {
			writers.close()
		}
		if changes != nil {
			changes.close()
		}
		if composed != nil {
			composed.close()
		}
	})
	c.workers.Wait()
	return nil
}

// EnableChanges adds abstraction.storage/content-changes@1 to this endpoint.
// observe authorizes each Observe and List call on ChangesResource; the read
// policy filters every change and listed object per digest. The present objects
// of a Lister provider are recorded without being journaled, and the provider is
// polled every interval for external additions and deletions. capacity bounds
// the journal. Configure it before Serve.
func (h *Component) EnableChanges(observe Policy, interval time.Duration, capacity int) error {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()
	if h.serving || h.ctx.Err() != nil {
		return errors.New("storage: configure change observation before Serve")
	}
	if observe == nil || capacity < 1 || interval <= 0 {
		return errChangesUnsupported
	}
	journal, err := newChangeJournal(h.registry.store, h.registry.policy, observe, capacity)
	if err != nil {
		return err
	}
	journal.expiry = h.expiry
	h.changes, h.interval = journal, interval
	return nil
}

// ChangesAvailable reports whether change observation is configured and serving.
func (h *Component) ChangesAvailable() bool {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()
	return h.changes != nil && h.ctx.Err() == nil
}

// EnableWriter adds abstraction.storage/content-writer@1 to this endpoint. The
// configured store must supply Local and Writable. The write policy is separate
// from the read policy; limit is the maximum declared object size in bytes.
// records is service-owned atomic state at the absolute recordPath; this host
// must be its only writer. Existing identities are restored and staging left by
// their unfinished uploads is removed before this returns.
func (h *Component) EnableWriter(policy Policy, limit int64, records casapi.Store, recordPath string) error {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()
	if h.serving || h.ctx.Err() != nil {
		return errors.New("storage: configure writer before Serve")
	}
	if policy == nil || limit < 1 || records == nil || !filepath.IsAbs(recordPath) {
		return errors.New("storage: explicit write policy, positive size limit and service-owned record store required")
	}
	store, ok := h.registry.store.(WritableStore)
	if !ok {
		return errors.New("storage: provider does not support bounded writes")
	}
	w, err := newWriters(store, policy, limit, records, recordPath, time.Now)
	if err != nil {
		return err
	}
	w.expiry = h.expiry
	w.report = func(err error) {
		if h.OnError != nil {
			h.OnError(err)
		}
	}
	w.failed(w.unreported)
	w.unreported = nil
	if h.removals != nil {
		w.holds = h.removals.activeHolds
	}
	h.writers = w
	return nil
}

// WriterAvailable reports whether the writer profile is configured and serving.
func (h *Component) WriterAvailable() bool {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()
	return h.writers != nil && h.ctx.Err() == nil
}
func (h *Host) Serve(ctx context.Context) error {
	if err := h.Component.Start(ctx); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { h.Close() })
	defer stop()
	defer h.workers.Wait()
	defer h.Close()
	defer func() {
		if h.OnStopped != nil {
			h.OnStopped()
		}
	}()
	for {
		conn, e := h.listener.Accept()
		if e != nil {
			if h.ctx.Err() != nil || ctx.Err() != nil {
				return nil
			}
			return e
		}
		place, admitted := h.slots.TakePlace(conn)
		if !admitted {
			continue
		}
		h.workers.Add(1)
		go func() {
			defer h.workers.Done()
			defer place.Release()
			defer conn.Close()
			callCtx, cancel := context.WithCancel(listen.WithPlace(h.ctx, place))
			defer cancel()
			call, e := listen.ReceiveFramed(callCtx, conn, listen.Program, MaxFrameBytes)
			if call != nil {
				defer call.Close()
			}
			if e == nil {
				reply, private := h.Component.archiveRestore(call, callCtx)
				if !private {
					reply, private = h.Component.archiveKeep(call, callCtx, h.spawn)
				}
				if !private {
					reply, e = api.ServeEndpointContext(listen.CallContext(call), call.Frame, "openabstractions", "", h.Component.Services(call, callCtx)...)
				}
				if e == nil {
					e = call.Reply(reply)
				}
			}
			if e != nil && h.OnError != nil && h.ctx.Err() == nil {
				h.OnError(errors.New("storage: framed request failed"))
			}
		}()
	}
}

// spawn runs work that a call starts beyond its own deadline. Serve joins
// it; the call's own worker counts, so the join cannot have begun.
func (h *Host) spawn(work func()) {
	h.workers.Add(1)
	go func() {
		defer h.workers.Done()
		work()
	}()
}

// Start begins expiration and change polling for this component lifetime.
// Close joins the background workers. A cancelled parent closes the component.
func (h *Component) Start(ctx context.Context) error {
	h.lifecycle.Lock()
	if h.serving {
		h.lifecycle.Unlock()
		return errors.New("storage: component already started")
	}
	if h.ctx.Err() != nil || ctx == nil || ctx.Err() != nil {
		h.lifecycle.Unlock()
		return errors.New("storage: component closed or context cancelled")
	}
	h.serving = true
	writers, changes, interval, composed := h.writers, h.changes, h.interval, h.inventory
	var restoreWork func(context.Context, ArchivePlacement, ArchiveRelease)
	if writers != nil && h.removals != nil {
		restoreWork = h.removals.options.ArchiveRestoreWork
		if restoreWork != nil {
			h.workers.Add(1)
		}
	}
	h.workers.Add(1)
	if changes != nil {
		h.workers.Add(1)
	}
	h.stopStart = context.AfterFunc(ctx, func() { h.Close() })
	h.lifecycle.Unlock()
	if restoreWork != nil {
		go func() {
			defer h.workers.Done()
			restoreWork(h.ctx, writers.placeArchive, writers.releaseArchive)
		}()
	}
	if writers != nil && changes != nil {
		writers.mu.Lock()
		writers.onCommitted = changes.committed
		writers.mu.Unlock()
	}
	if changes != nil {
		go func() {
			defer h.workers.Done()
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-h.ctx.Done():
					return
				case <-ticker.C:
					changes.poll()
				}
			}
		}()
	}
	// The sweep runs when the soonest held entry expires and sleeps while
	// none is held; the first pass covers identities restored at load.
	go func() {
		defer h.workers.Done()
		var timer *time.Timer
		var wake <-chan time.Time
		defer func() {
			if timer != nil {
				timer.Stop()
			}
		}()
		for {
			h.expiry.begin()
			next := h.registry.sweep()
			if writers != nil {
				next.join(writers.sweep())
			}
			if composed != nil {
				next.join(composed.sweep())
			}
			if changes != nil {
				next.join(changes.sweep())
			}
			timer, wake = h.expiry.arm(timer, next)
			select {
			case <-h.ctx.Done():
				return
			case <-wake:
			case <-h.expiry.kick:
			}
		}
	}()
	return nil
}

// Services derives the subject from this exact authenticated call. A failed
// peer proof leaves an empty scope, which every receiver refuses. The composing
// host must cancel callCtx after replying so per-call cancellation hooks are
// released; its call context should also carry a bounded deadline.
func (h *Component) Services(call *listen.FramedCall, callCtx context.Context) []api.ServedService {
	if callCtx == nil {
		callCtx = context.Background()
	}
	// The hosting listener owns the per-call deadline; the component's own
	// shutdown must also cancel in-flight policy decisions on a shared endpoint.
	active, cancel := context.WithCancel(callCtx)
	stop := context.AfterFunc(h.ctx, cancel)
	stopCaller, endCaller := func() bool { return false }, func() {}
	if call != nil {
		// A handler also ends when its caller closes or its timeout_ms runs out.
		var caller context.Context
		caller, endCaller = api.CallContext(call.WaitContext(), call.Frame)
		stopCaller = context.AfterFunc(caller, cancel)
	}
	context.AfterFunc(active, func() { stop(); stopCaller(); endCaller() })
	var peer *identity.Peer
	if call != nil {
		proven, err := call.Peer()
		if err == nil {
			peer = proven
		}
	}
	return h.servicesFor(active, Caller{Peer: peer}, call)
}

// servicesFor serves a caller named by its proven Peer: its subject and scope
// are the native binding the Peer proves, and every enabled service is served.
func (h *Component) servicesFor(callCtx context.Context, caller Caller, call *listen.FramedCall) []api.ServedService {
	peer := caller.Peer
	scope := ""
	if binding := receivingNativeBinding(peer, h.owner); binding != nil {
		scope = binding.owner.scope()
		callCtx = context.WithValue(callCtx, nativeBindingKey{}, binding)
	}
	h.lifecycle.Lock()
	writers, changes, composed, removals := h.writers, h.changes, h.inventory, h.removals
	h.lifecycle.Unlock()
	services := []api.ServedService{&api.ContentReaderDispatcher{Handler: receiver{registry: h.registry, scope: scope, peer: peer, ctx: callCtx}}}
	if writers != nil {
		services = append(services, &api.ContentWriterDispatcher{Handler: writeReceiver{writers: writers, scope: scope, peer: peer, ctx: callCtx}})
	}
	if changes != nil {
		var wait context.Context
		if call != nil {
			wait = call.WaitContext()
		}
		services = append(services, &api.ContentChangesDispatcher{Handler: changesReceiver{journal: changes, scope: scope, peer: peer, ctx: callCtx, wait: wait}})
	}
	if composed != nil {
		services = append(services, &api.InventoryDispatcher{Handler: inventoryReceiver{inventory: composed, removal: removals, scope: scope, peer: peer, ctx: callCtx}})
		if composed.operatorGate != nil {
			services = append(services, &api.StorageOperatorDispatcher{Handler: inventoryReceiver{inventory: composed, removal: removals, scope: scope, peer: peer, ctx: callCtx, operator: true}})
		}
	}
	if removals != nil {
		receiver := removalReceiver{removal: removals, registry: h.registry, writers: writers, scope: scope, peer: peer, ctx: callCtx}
		services = append(services,
			&api.ContentRemoverDispatcher{Handler: receiver},
			&api.InventorySourceDispatcher{Handler: removalSource{receiver}},
			&api.HoldsDispatcher{Handler: holdsReceiver{removal: removals, scope: scope, peer: peer, ctx: callCtx}})
	}
	return services
}

func callerScope(peer *identity.Peer, owner string) string {
	scope, _ := callerCapture(peer, owner)
	return scope
}

// callerCapture keeps the legacy encoding and its observation at their
// existing owner. The canonical binding consumes the observation directly. The
// observation is the clean bound image path, or for a process inside an OA box
// the box's subject (identity ID-O1): two boxes of one image, and that image
// run outside every box, hold three distinct scopes.
func callerCapture(peer *identity.Peer, owner string) (string, string) {
	if peer == nil {
		return "", ""
	}
	s, verdict := identity.AdmitOwner(peer, identity.Need{User: listen.Program.User}, owner)
	if verdict != identity.OwnerAdmitted {
		return "", ""
	}
	observed, e := identity.ScopeProgram(peer, listen.Program.Path)
	if e != nil {
		return "", ""
	}
	return legacyOwnerProgramJSON(s.AccountKind, s.Account, observed), observed
}

// legacyOwnerProgramJSON preserves storage's retained raw JSON scope. It is
// distinct from acceptanceprovider's hashed owner-program scope and grants no
// identity proof. Existing records keep these exact bytes. A box subject keeps
// its own spelling, and no absolute image path spells one.
func legacyOwnerProgramJSON(kind, account, executable string) string {
	raw, _ := json.Marshal([]string{"owner-program@1", kind, account, identity.CleanScopeProgram(executable)})
	return string(raw)
}
