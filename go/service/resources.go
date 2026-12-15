package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	identity "github.com/openabstractions/abstraction-identity"
	storage "github.com/openabstractions/abstraction-storage/go"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
	contentdigest "github.com/openabstractions/abstraction-storage/go/digest"
	"io"
	"os"
	"sync"
	"time"
)

// Policy explicitly authorizes this content. It must honor ctx and be safe for
// concurrent calls. Same-account transport identity does not authorize content.
type Policy func(context.Context, *identity.Peer, string) error

// ErrPolicyUnavailable distinguishes a failed decision lookup from a refusal.
// Policy callbacks may wrap it to retain their native diagnostic cause.
var ErrPolicyUnavailable = errors.New("storage: content policy unavailable")

const MaxResources = 32
const MaxPerScope = 8
const IdleLifetime = 30 * time.Second

type resource struct {
	mu   sync.Mutex
	file *os.File
	// src is a profile's own object (EnableSources); file is then nil.
	src           Source
	initial       os.FileInfo
	stamp         string
	digest, scope string
	expires       time.Time
}

func (r *resource) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.src != nil {
		//unchecked: a closed resource has no reader left
		r.src.Close()
		r.src = nil
	}
	if r.file != nil {
		r.file.Close()
		r.file = nil
	}
}

type registry struct {
	// readStarting runs as each read of an open object starts; a test sets
	// it before the service serves.
	readStarting  func(offset int64)
	mu            sync.Mutex
	store         storage.Store
	policy        Policy
	resources     map[string]*resource
	pending       map[string]int
	pendingDigest map[string]int
	closed        bool
	now           func() time.Time
	expiry        *expiry
	// sources opens a profile's own objects the store does not hold.
	sources SourceFor
	// present reports a profile's own object for the caller, and whether the
	// caller may keep such objects at all.
	present PresentFor
	// hooks, when set, decide every reader call and answer Missing in place
	// of policy and present.
	hooks CallerHooks
}

// readPolicy is the reader's decision for a named caller.
func (r *registry) readPolicy() callerPolicy {
	if r.hooks.Read != nil {
		return r.hooks.Read
	}
	return func(ctx context.Context, caller Caller, digest string) error {
		return r.policy(ctx, caller.Peer, digest)
	}
}

func newRegistry(store storage.Store, policy Policy) *registry {
	return &registry{store: store, policy: policy, resources: map[string]*resource{}, pending: map[string]int{}, pendingDigest: map[string]int{}, now: time.Now}
}
func (r *registry) sweep() soonest {
	r.mu.Lock()
	var expired []*resource
	var next soonest
	now := r.now()
	for h, v := range r.resources {
		if !now.Before(v.expires) {
			delete(r.resources, h)
			expired = append(expired, v)
		} else {
			next.add(v.expires.Sub(now))
		}
	}
	r.mu.Unlock()
	for _, v := range expired {
		v.close()
	}
	return next
}
func (r *registry) close() {
	r.mu.Lock()
	r.closed = true
	old := r.resources
	r.resources = map[string]*resource{}
	r.mu.Unlock()
	for _, v := range old {
		v.close()
	}
}

type receiver struct {
	registry *registry
	scope    string
	peer     *identity.Peer
	ctx      context.Context
}

func (c receiver) authorization(digest string) string {
	return decideFor(c.ctx, c.scope, c.registry.readPolicy(), callerOf(c.ctx, c.peer), digest)
}

// decide returns "" for an explicit permit, unavailable for a failed decision
// lookup and forbidden for every evaluated refusal.
func decide(ctx context.Context, scope string, policy Policy, peer *identity.Peer, digest string) string {
	if scope == "" {
		return "forbidden"
	}
	if ctx.Err() != nil {
		return "unavailable"
	}
	return policyStatus(ctx, policy(ctx, peer, digest))
}

// decideFor decides as decide does, for a named caller.
func decideFor(ctx context.Context, scope string, policy callerPolicy, caller Caller, digest string) string {
	if scope == "" {
		return "forbidden"
	}
	if ctx.Err() != nil {
		return "unavailable"
	}
	return policyStatus(ctx, policy(ctx, caller, digest))
}

// policyStatus maps a policy result: "" permits, unavailable for a failed
// lookup or ended context, forbidden for every other refusal.
func policyStatus(ctx context.Context, err error) string {
	if ctx.Err() != nil || errors.Is(err, ErrPolicyUnavailable) {
		return "unavailable"
	}
	if err != nil {
		return "forbidden"
	}
	return ""
}
func (c receiver) Open(digest string) (api.OpenResult, error) {
	result := func(s api.OpenOutcome) (api.OpenResult, error) { return api.OpenResult{Outcome: s}, nil }
	if !contentdigest.Valid(digest) {
		return result(api.OpenOutcomeInvalid)
	}
	if status := c.authorization(digest); status != "" {
		return result(openOutcome(status))
	}
	local, ok := c.registry.store.(storage.Local)
	if !ok {
		return result(api.OpenOutcomeUnsupported)
	}
	r := c.registry
	r.sweep()
	r.mu.Lock()
	count, total := 0, 0
	for scope, n := range r.pending {
		total += n
		if ownsScope(c.ctx, c.scope, scope) {
			count += n
		}
	}
	total += len(r.resources)
	for _, v := range r.resources {
		if ownsScope(c.ctx, c.scope, v.scope) {
			count++
		}
	}
	if r.closed {
		r.mu.Unlock()
		return result(api.OpenOutcomeUnavailable)
	}
	if total >= MaxResources || count >= MaxPerScope {
		r.mu.Unlock()
		return result(api.OpenOutcomeExhausted)
	}
	r.pending[c.scope]++
	r.pendingDigest[digest]++
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.pending[c.scope]--
		r.pendingDigest[digest]--
		if r.pendingDigest[digest] == 0 {
			delete(r.pendingDigest, digest)
		}
		if r.pending[c.scope] == 0 {
			delete(r.pending, c.scope)
		}
		r.mu.Unlock()
	}()
	ref, found := r.store.Find(digest)
	if !found && r.sources != nil {
		return c.openSource(digest)
	}
	if !found {
		return result(api.OpenOutcomeNotFound)
	}
	if ref.Digest != digest {
		return result(api.OpenOutcomeUnsupported)
	}
	path := local.Path(ref)
	before, e := os.Lstat(path)
	if e != nil {
		return result(api.OpenOutcomeUnavailable)
	}
	if !before.Mode().IsRegular() {
		return result(api.OpenOutcomeUnsupported)
	}
	f, e := openRegular(path)
	if e != nil {
		return result(api.OpenOutcomeUnavailable)
	}
	keep := false
	defer func() {
		if !keep {
			f.Close()
		}
	}()
	stamp, info, e := identity.FileStamp(f)
	if e != nil || !info.Mode().IsRegular() || !os.SameFile(before, info) || info.Size() < 0 {
		return result(api.OpenOutcomeUnavailable)
	}
	if c.ctx.Err() != nil {
		return result(api.OpenOutcomeUnavailable)
	}
	var nonce [24]byte
	if _, e = rand.Read(nonce[:]); e != nil {
		return result(api.OpenOutcomeUnavailable)
	}
	handle := hex.EncodeToString(nonce[:])
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return result(api.OpenOutcomeUnavailable)
	}
	r.resources[handle] = &resource{file: f, initial: info, stamp: stamp, digest: digest, scope: c.scope, expires: r.now().Add(IdleLifetime)}
	r.expiry.note(IdleLifetime)
	keep = true
	return api.OpenResult{Outcome: api.OpenOutcomeOpened, Resource: &api.Resource{Handle: handle, Digest: digest, Size: info.Size(), Verification: api.VerificationUnverified}}, nil
}
func (c receiver) find(handle string) (*resource, string) {
	r := c.registry
	r.sweep()
	r.mu.Lock()
	defer r.mu.Unlock()
	v := r.resources[handle]
	if v == nil {
		return nil, "gap"
	}
	if !ownsScope(c.ctx, c.scope, v.scope) {
		return nil, "forbidden"
	}
	return v, ""
}

func (c receiver) Read(handle string, offset, maxBytes int64) (api.ReadResult, error) {
	result := func(s api.ReadOutcome) (api.ReadResult, error) { return api.ReadResult{Outcome: s}, nil }
	if offset < 0 || maxBytes < 1 || maxBytes > 65536 || len(handle) > 128 {
		return result(api.ReadOutcomeInvalid)
	}
	if c.scope == "" {
		return result(api.ReadOutcomeForbidden)
	}
	v, status := c.find(handle)
	if v == nil {
		return result(readOutcome(status))
	}
	if status := c.authorization(v.digest); status != "" {
		return result(readOutcome(status))
	}
	r := c.registry
	r.mu.Lock()
	if r.resources[handle] != v {
		r.mu.Unlock()
		return result(api.ReadOutcomeGap)
	}
	v.expires = r.now().Add(IdleLifetime)
	r.mu.Unlock()
	r.expiry.note(IdleLifetime)
	if r.readStarting != nil {
		r.readStarting(offset)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.src != nil {
		return c.readSource(v, offset, maxBytes)
	}
	if v.file == nil {
		return result(api.ReadOutcomeGap)
	}
	changed := func() (api.ReadResult, error) {
		v.file.Close()
		v.file = nil
		r.mu.Lock()
		delete(r.resources, handle)
		r.mu.Unlock()
		return result(api.ReadOutcomeChanged)
	}
	before, _, e := identity.FileStamp(v.file)
	if e != nil {
		return result(api.ReadOutcomeUnavailable)
	}
	if before != v.stamp {
		return changed()
	}
	total := v.initial.Size()
	if offset > total {
		return result(api.ReadOutcomeInvalid)
	}
	n := maxBytes
	if n > total-offset {
		n = total - offset
	}
	data := make([]byte, int(n))
	read, e := v.file.ReadAt(data, offset)
	if e != nil && e != io.EOF {
		return result(api.ReadOutcomeUnavailable)
	}
	after, _, e := identity.FileStamp(v.file)
	if e != nil {
		return result(api.ReadOutcomeUnavailable)
	}
	if after != v.stamp || int64(read) != n {
		return changed()
	}
	if c.ctx.Err() != nil {
		return result(api.ReadOutcomeUnavailable)
	}
	return api.ReadResult{Outcome: api.ReadOutcomeData, Chunk: &api.Chunk{Offset: offset, Total: total, Data: data, EOF: offset+n == total}}, nil
}
func (c receiver) Close(handle string) (api.CloseResult, error) {
	if c.scope == "" {
		return api.CloseResult{Outcome: api.CloseOutcomeForbidden}, nil
	}
	v, status := c.find(handle)
	if v == nil {
		return api.CloseResult{Outcome: closeOutcome(status)}, nil
	}
	r := c.registry
	r.mu.Lock()
	if r.resources[handle] != v {
		r.mu.Unlock()
		return api.CloseResult{Outcome: api.CloseOutcomeGap}, nil
	}
	delete(r.resources, handle)
	r.mu.Unlock()
	v.close()
	return api.CloseResult{Outcome: api.CloseOutcomeClosed}, nil
}
