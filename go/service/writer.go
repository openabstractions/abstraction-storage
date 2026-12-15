package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	cas "github.com/openabstractions/abstraction-cas/go"
	casapi "github.com/openabstractions/abstraction-cas/go/api"
	identity "github.com/openabstractions/abstraction-identity"
	storage "github.com/openabstractions/abstraction-storage/go"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
	contentdigest "github.com/openabstractions/abstraction-storage/go/digest"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const MaxUploads = 16
const MaxUploadsPerScope = 4
const MaxRequestRecords = 256
const MaxAppendBytes = 65536

// Keep the public untyped constant equal to the canonical bound.
const _ = uint(MaxAppendBytes - api.MaxAppendBytes)
const _ = uint(api.MaxAppendBytes - MaxAppendBytes)

// possessionPattern names the staging files of uploads that prove bytes the
// store already holds (STO-W6). Startup removes every leftover one.
const possessionPattern = "possession-*.part"

// RequestRetention bounds how long a request identity is remembered after its
// last Begin, Commit or present result, across provider restarts.
const RequestRetention = 10 * time.Minute

// WritableStore is the provider shape the writer adapts. Place chooses the
// staging location without effects, Local projects it for this service, and
// Commit makes the complete staged bytes findable in one provider step. A
// provider that also offers storage.Reserving gives each upload a
// reservation of its own (STO-W17).
type WritableStore interface {
	storage.Store
	storage.Local
	storage.Writable
}

// reservingStore is the writer's provider with Reserve and Discard.
type reservingStore interface {
	WritableStore
	storage.Reserving
}

// sharedReservations adapts a provider that offers only Place: every upload
// of a digest stages at Place's one location, which Reserve empties and
// Discard removes, as the writer did before STO-W17.
type sharedReservations struct{ WritableStore }

func (s sharedReservations) Reserve(digest string, size int64) (storage.Ref, error) {
	ref, err := s.Place(digest, size)
	if err != nil {
		return ref, err
	}
	path := s.Path(ref)
	if found, ok := s.Find(digest); ok && s.Path(found) == path || path == "" || !filepath.IsAbs(path) {
		return ref, nil
	}
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return ref, nil
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return storage.Ref{}, err
	}
	return ref, f.Close()
}

func (s sharedReservations) Discard(ref storage.Ref) error {
	path := s.Path(ref)
	if found, ok := s.Find(ref.Digest); ok && s.Path(found) == path || !filepath.IsAbs(path) {
		return nil
	}
	return removeStaged(path)
}

type upload struct {
	mu            sync.Mutex
	file          *os.File
	path          string
	ref           storage.Ref
	sum           hash.Hash
	handle, key   string
	digest, scope string
	// busyKey indexes the upload in w.digests: the digest, or for a sealed
	// upload, which is its program's own, the scope and the digest.
	busyKey        string
	size, received int64
	// written mirrors received for the write guard, which reads it under
	// the writer mutex alone (STO-W14).
	written     atomic.Int64
	ready, done bool
	expires     time.Time
	// head keeps the first HeadBytes accepted bytes for the WritePublish
	// decision (STO-W11).
	head []byte
	// requireBytes: the policy permitted Begin only on proof of the bytes.
	// existing: the object was already stored at Begin; the upload stages in
	// a possession file beside the writer's records and publishes nothing.
	requireBytes, existing bool
	// staged is the profile's own staging; file is then nil.
	staged Staging
}

// discard releases the staged bytes and returns what failed. The caller has
// already removed the upload from every index.
func (u *upload) discard(store storage.Reserving) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.done = true
	if u.staged != nil {
		err := u.staged.Discard()
		u.staged = nil
		return err
	}
	if u.file == nil {
		return nil
	}
	err := errors.Join(closeStaged(u.path, u.file.Close()), unstage(store, u.existing, u.path, u.ref))
	u.file = nil
	return err
}

// unstage removes an upload's staged bytes: its possession file, or its own
// reservation through the provider's Discard (STO-W17). Another writer's
// reservation of the same digest stays.
func unstage(store storage.Reserving, existing bool, path string, ref storage.Ref) error {
	if existing {
		return removeStaged(path)
	}
	if err := store.Discard(ref); err != nil {
		return fmt.Errorf("storage writer: discard the reservation of %s: %w", ref.Digest, err)
	}
	return nil
}

// closeStaged names a failed close of a staging file.
func closeStaged(path string, err error) error {
	if err != nil {
		return fmt.Errorf("storage writer: close staging %s: %w", path, err)
	}
	return nil
}

// removeStaged deletes a staging file. One that is already gone is not a failure.
func removeStaged(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("storage writer: remove staging %s: %w", path, err)
	}
	return nil
}

// savedIdentities names a failed save of the request identity record.
func savedIdentities(err error) error {
	if err != nil {
		return fmt.Errorf("storage writer: persist request identities: %w", err)
	}
	return nil
}

// requestRecord is one identity. handle names its live upload; an empty handle
// with no stored result is an unfinished identity that Begin may resume anew.
type requestRecord struct {
	digest        string
	size          int64
	handle        string
	stored        *api.Stored
	expires       time.Time
	native        *nativeOwner
	publishedFile string
	// sealed: the upload stages sealed; until it holds a result its
	// identity stays out of the saved records.
	sealed bool
}

func (r *requestRecord) heldArchiveReceipt(request string) bool {
	return r.native != nil && validArchiveWriteRequest(request) && r.stored != nil && r.stored.Evidence == api.EvidenceHashed &&
		r.publishedFile != ""
}

var archiveStagedKey = nativeArchiveStagedKey

type writers struct {
	mu     sync.Mutex
	store  reservingStore
	policy Policy
	// hooks, when set, decide and stage every writer call in place of
	// policy, staging and room.
	hooks       CallerHooks
	limit       int64
	uploads     map[string]*upload
	digests     map[string]*upload
	records     map[string]*requestRecord
	recordStore casapi.Store
	recordPath  string
	saver       *recordSaver
	closed      bool
	fenced      bool
	// line holds the Begins waiting for a place, oldest first; woken holds
	// the waiters woken for a place they have not taken yet.
	line   []*placeWaiter
	woken  []*placeWaiter
	now    func() time.Time
	expiry *expiry
	// onCommitted is called after a successful publish, outside the writer
	// mutex. It is set before Serve and never changed afterwards.
	onCommitted func(digest string, size int64)
	// report receives failures no reply carries: staging cleanup, and identity
	// saves whose outcome the reply has already fixed. It is set before Serve;
	// nil drops them.
	report func(error)
	// guard is the write guard and its ledger (STO-W14, STO-W15), set before
	// Serve; holds lists each program's actively held digests, set when the
	// declared-hold table is enabled.
	guard *guard
	holds func() map[ledgerWriter][]string
	// staging is a profile's own staging (EnableStaging); nil stages every
	// upload in the store.
	staging StagingFor
	// room frees a staging profile's own objects before a write is refused
	// for want of disk space (EnableRoom); nil frees nothing.
	room RoomMaker
	// unreported holds staging cleanup failures from load until report is set.
	unreported error
}

// failed hands a non-nil failure to report. Call it without holding w.mu.
func (w *writers) failed(err error) {
	if err != nil && w.report != nil {
		w.report(err)
	}
}

// newWriters restores durable identities before any call is served.
func newWriters(store WritableStore, policy Policy, limit int64, records casapi.Store, recordPath string, now func() time.Time) (*writers, error) {
	reserving, ok := store.(reservingStore)
	if composed, isComposed := store.(interface{ Reserves() bool }); !ok || isComposed && !composed.Reserves() {
		reserving = sharedReservations{store}
	}
	w := &writers{store: reserving, policy: policy, limit: limit, uploads: map[string]*upload{}, digests: map[string]*upload{}, records: map[string]*requestRecord{}, recordStore: records, recordPath: recordPath, now: now}
	if err := w.load(); err != nil {
		return nil, err
	}
	// A possession file outlives no provider lifetime: the bytes it staged
	// were already stored, and its upload cannot resume (STO-W6, STO-W9).
	if leftovers, err := filepath.Glob(filepath.Join(filepath.Dir(recordPath), possessionPattern)); err == nil {
		for _, path := range leftovers {
			w.unreported = errors.Join(w.unreported, removeStaged(path))
		}
	}
	return w, nil
}

// beginWaiting runs when a Begin starts to wait for a place; tests replace it.
var beginWaiting = func() {}

// placeWaiter is one Begin waiting in line for a place.
type placeWaiter struct {
	c    writeReceiver
	wake chan struct{}
}

// placesLocked counts the live uploads and promised places in all and of
// c's subject. The caller holds w.mu.
func (w *writers) placesLocked(c writeReceiver) (all, own int) {
	for _, u := range w.uploads {
		all++
		if ownsScope(c.ctx, c.scope, u.scope) {
			own++
		}
	}
	for _, waiter := range w.woken {
		all++
		if ownsScope(c.ctx, c.scope, waiter.c.scope) {
			own++
		}
	}
	return all, own
}

func placeFree(all, own int) bool { return all < MaxUploads && own < MaxUploadsPerScope }

// freeLocked wakes the oldest waiters that now find a place, in arrival
// order. The caller holds w.mu.
func (w *writers) freeLocked() {
	for i := 0; i < len(w.line); {
		waiter := w.line[i]
		if !placeFree(w.placesLocked(waiter.c)) {
			i++
			continue
		}
		w.line = append(w.line[:i], w.line[i+1:]...)
		w.woken = append(w.woken, waiter)
		close(waiter.wake)
	}
}

// fenceLocked fences the writer after its records changed under it; the
// waiting Begins wake to answer unavailable. The caller holds w.mu.
func (w *writers) fenceLocked() {
	w.fenced = true
	w.wakeAllLocked()
}

// wakeAllLocked wakes every waiting Begin, for a writer that admits none
// any more. The caller holds w.mu.
func (w *writers) wakeAllLocked() {
	for _, waiter := range w.line {
		close(waiter.wake)
	}
	w.line = nil
}

// unpromiseLocked takes back a woken waiter's place and reports whether it
// held one. The caller holds w.mu.
func (w *writers) unpromiseLocked(waiter *placeWaiter) bool {
	for i, o := range w.woken {
		if o == waiter {
			w.woken = append(w.woken[:i], w.woken[i+1:]...)
			return true
		}
	}
	return false
}

// unlink removes an upload from the indexes. forget deletes its identity;
// otherwise the identity remains unfinished. It reports whether persisted state
// changed. The caller holds w.mu.
func (w *writers) unlink(u *upload, forget bool) bool {
	if w.uploads[u.handle] == u {
		delete(w.uploads, u.handle)
		w.freeLocked()
	}
	if w.digests[u.busyKey] == u {
		delete(w.digests, u.busyKey)
	}
	rec := w.records[u.key]
	if rec == nil || rec.handle != u.handle {
		return false
	}
	if forget {
		delete(w.records, u.key)
		return true
	}
	rec.handle = ""
	return false
}

func (w *writers) sweep() soonest {
	w.mu.Lock()
	now := w.now()
	var expired []*upload
	var next soonest
	for _, u := range w.uploads {
		switch {
		case u.ready && !now.Before(u.expires):
			w.unlink(u, false)
			expired = append(expired, u)
		case u.ready:
			next.add(u.expires.Sub(now))
		}
	}
	changed := false
	for key, rec := range w.records {
		_, request, _ := strings.Cut(key, "\x00")
		if rec.heldArchiveReceipt(request) || (rec.stored == nil && rec.handle != "") {
			continue
		}
		if !now.Before(rec.expires) {
			delete(w.records, key)
			changed = true
		} else {
			next.add(rec.expires.Sub(now))
		}
	}
	var saveErr error
	if changed && !w.closed {
		saveErr = savedIdentities(w.saveLocked())
	}
	w.mu.Unlock()
	w.failed(saveErr)
	for _, u := range expired {
		w.failed(u.discard(w.store))
	}
	return next
}

// close discards staged uploads. Persisted identities remain for restart.
func (w *writers) close() {
	w.mu.Lock()
	w.closed = true
	w.wakeAllLocked()
	old := w.uploads
	w.uploads, w.digests, w.records = map[string]*upload{}, map[string]*upload{}, map[string]*requestRecord{}
	w.mu.Unlock()
	for _, u := range old {
		w.failed(u.discard(w.store))
	}
}

func validRequest(request string) bool {
	if len(request) < 16 || len(request) > 128 {
		return false
	}
	for _, c := range request {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

type writeReceiver struct {
	writers *writers
	scope   string
	peer    *identity.Peer
	ctx     context.Context
	// promised is the waiter whose place this Begin was woken for.
	promised *placeWaiter
}

type archiveWrite struct {
	request, digest string
	size            int64
	check           func(context.Context, WriteCall) error
}
type archiveWriteKey struct{}

func archiveWriteOf(ctx context.Context) *archiveWrite {
	admission, _ := ctx.Value(archiveWriteKey{}).(*archiveWrite)
	return admission
}

func (c writeReceiver) writePolicy(ctx context.Context, caller Caller, digest string) error {
	admission := archiveWriteOf(ctx)
	if admission == nil {
		if c.writers.hooks.Write != nil {
			return c.writers.hooks.Write(ctx, caller, digest)
		}
		return c.writers.policy(ctx, caller.Peer, digest)
	}
	call, ok := WriteCallFrom(ctx)
	if !ok || digest != admission.digest || call.Size != admission.size {
		return errors.New("storage: archive placement differs from its admission")
	}
	return admission.check(ctx, call)
}

// authorization decides one writer call; the policy reads call from its
// context (STO-W11).
func (c writeReceiver) authorization(digest string, call WriteCall) string {
	return decideFor(WithWriteCall(c.ctx, call), c.scope, c.writePolicy, callerOf(c.ctx, c.peer), digest)
}

// beginAuthorization decides Begin. A policy answering ErrRequireBytes
// permits it on proof of the bytes (STO-W6, STO-W12).
func (c writeReceiver) beginAuthorization(digest string, size int64) (string, bool) {
	if c.scope == "" {
		return "forbidden", false
	}
	ctx := WithWriteCall(c.ctx, WriteCall{Stage: WriteBegin, Size: size})
	if ctx.Err() != nil {
		return "unavailable", false
	}
	err := c.writePolicy(ctx, callerOf(c.ctx, c.peer), digest)
	if errors.Is(err, ErrRequireBytes) && ctx.Err() == nil {
		return "", true
	}
	return policyStatus(ctx, err), false
}

func (c writeReceiver) Begin(request, digest string, size int64) (api.BeginResult, error) {
	w := c.writers
	if c.promised != nil {
		// A woken waiter that leaves without taking its place hands it on.
		defer func() {
			w.mu.Lock()
			w.unpromiseLocked(c.promised)
			w.freeLocked()
			w.mu.Unlock()
		}()
	}
	result := func(s api.BeginOutcome) (api.BeginResult, error) {
		return api.BeginResult{Outcome: s, Limit: w.limit}, nil
	}
	unavailable := api.BeginResult{Outcome: api.BeginOutcomeUnavailable}
	admission := archiveWriteOf(c.ctx)
	if !validRequest(request) || !contentdigest.Valid(digest) || size < 0 ||
		admission == nil && validArchiveWriteRequest(request) ||
		admission != nil && (request != admission.request || digest != admission.digest || size != admission.size) {
		return api.BeginResult{Outcome: api.BeginOutcomeInvalid}, nil
	}
	status, requireBytes := c.beginAuthorization(digest, size)
	if status != "" {
		return api.BeginResult{Outcome: beginOutcome(status)}, nil
	}
	if size > w.limit && admission == nil {
		return result(api.BeginOutcomeTooLarge)
	}
	w.sweep()
	budget := c.budgetBefore(digest, size)
	key := c.scope + "\x00" + request
	w.mu.Lock()
	if w.closed || !w.currentLocked() {
		w.mu.Unlock()
		return unavailable, nil
	}
	rec := w.records[key]
	if binding := nativeBindingOf(c.ctx); binding != nil {
		if c.scope != binding.owner.scope() || rec != nil && (rec.native == nil || !rec.native.sameProgram(binding.owner)) {
			w.mu.Unlock()
			return unavailable, nil
		}
		legacyKey := binding.legacy + "\x00" + request
		legacy := w.records[legacyKey]
		if rec != nil && legacy != nil {
			w.mu.Unlock()
			return result(api.BeginOutcomeConflict)
		}
		if legacy != nil {
			key, rec = legacyKey, legacy
		}
	}
	if rec != nil {
		if rec.digest != digest || rec.size != size {
			w.mu.Unlock()
			return result(api.BeginOutcomeConflict)
		}
		// A writer that must prove the bytes gets no replay of a present
		// answer; its upload starts anew (STO-W6).
		if rec.stored != nil && rec.handle == "" && requireBytes && rec.stored.Evidence == api.EvidenceNamed {
			rec.stored = nil
		}
		if rec.stored != nil && rec.handle == "" {
			stored := *rec.stored
			w.mu.Unlock()
			outcome := "committed"
			if stored.Evidence == api.EvidenceNamed {
				outcome = "present"
			}
			return api.BeginResult{Outcome: beginOutcome(outcome), Stored: &stored, Limit: w.limit}, nil
		}
		if rec.handle != "" {
			u := w.uploads[rec.handle]
			if u == nil || !u.ready {
				w.mu.Unlock()
				return result(api.BeginOutcomeBusy)
			}
			u.expires = w.now().Add(IdleLifetime)
			w.mu.Unlock()
			w.expiry.note(IdleLifetime)
			u.mu.Lock()
			defer u.mu.Unlock()
			if u.done {
				// A commit in progress finished while this call waited.
				w.mu.Lock()
				var stored *api.Stored
				if w.records[key] == rec && rec.handle == "" && rec.stored != nil {
					copied := *rec.stored
					stored = &copied
				}
				w.mu.Unlock()
				if stored != nil {
					return api.BeginResult{Outcome: api.BeginOutcomeCommitted, Stored: stored, Limit: w.limit}, nil
				}
				return result(api.BeginOutcomeBusy)
			}
			return api.BeginResult{Outcome: api.BeginOutcomeStarted, Upload: &api.Upload{Handle: u.handle, Digest: u.digest, Size: u.size, Received: u.received}, Limit: w.limit}, nil
		}
		// An unfinished identity from an expired upload or an earlier provider
		// lifetime starts a new upload of the same content.
	}
	retainedScope := c.scope
	if rec != nil {
		retainedScope, _, _ = strings.Cut(key, "\x00")
	}
	sealed := requireBytes && (w.staging != nil || w.hooks.Staging != nil)
	busyKey := digest
	if sealed {
		busyKey = retainedScope + "\x00" + digest
	}
	if w.digests[busyKey] != nil {
		w.mu.Unlock()
		return result(api.BeginOutcomeBusy)
	}
	promised := c.promised != nil && w.unpromiseLocked(c.promised)
	if !placeFree(w.placesLocked(c)) || !promised && len(w.line) > 0 {
		// The upload waits in line for a place, in arrival order, until
		// the caller's context ends; then it answers exhausted as before.
		waiter := &placeWaiter{c: c, wake: make(chan struct{})}
		if promised {
			w.line = append([]*placeWaiter{waiter}, w.line...)
		} else {
			w.line = append(w.line, waiter)
		}
		w.freeLocked()
		w.mu.Unlock()
		beginWaiting()
		// Begin is a declared wait: the dispatch runs it without a place.
		var waited error
		select {
		case <-waiter.wake:
		case <-c.ctx.Done():
			waited = c.ctx.Err()
		}
		woke := waited == nil
		if woke {
			c.promised = waiter
			return c.Begin(request, digest, size)
		}
		w.mu.Lock()
		for i, o := range w.line {
			if o == waiter {
				w.line = append(w.line[:i], w.line[i+1:]...)
				break
			}
		}
		if w.unpromiseLocked(waiter) {
			w.freeLocked()
		}
		ended := w.closed || w.fenced
		w.mu.Unlock()
		if ended {
			return unavailable, nil
		}
		return result(api.BeginOutcomeExhausted)
	}
	if rec == nil && len(w.records) >= MaxRequestRecords {
		w.mu.Unlock()
		return result(api.BeginOutcomeExhausted)
	}
	// The write guard refuses new bytes below the disk's floor and beyond
	// the person's per-app budget (STO-W14, STO-W15).
	// An archive restore keeps the floor and is no app's bytes.
	if admission == nil && !c.admitBudgetLocked(budget, size) || !c.admitSpaceLocked(digest, size) &&
		!(admission == nil && requireBytes && c.makeRoomLocked(key, rec, busyKey, digest, size)) {
		w.mu.Unlock()
		return result(api.BeginOutcomeExhausted)
	}
	var nonce [24]byte
	if _, e := rand.Read(nonce[:]); e != nil {
		w.mu.Unlock()
		return unavailable, nil
	}
	u := &upload{handle: hex.EncodeToString(nonce[:]), key: key, digest: digest, scope: retainedScope, busyKey: busyKey, size: size, requireBytes: requireBytes}
	w.uploads[u.handle], w.digests[busyKey] = u, u
	created := rec == nil
	if created {
		rec = &requestRecord{digest: digest, size: size, sealed: sealed}
		if binding := nativeBindingOf(c.ctx); binding != nil {
			captured := binding.owner
			rec.native = &captured
		}
		w.records[key] = rec
	}
	previousExpiry := rec.expires
	rec.handle, rec.expires = u.handle, w.now().Add(RequestRetention)
	// The identity is durable before any provider lookup or staging effect.
	if err := w.saveUnlocking(); err != nil {
		delete(w.uploads, u.handle)
		w.freeLocked()
		delete(w.digests, busyKey)
		if created {
			delete(w.records, key)
		} else {
			rec.handle, rec.expires = "", previousExpiry
		}
		w.mu.Unlock()
		return unavailable, nil
	}
	w.mu.Unlock()

	if requireBytes && (w.staging != nil || w.hooks.Staging != nil) {
		if staged := w.stagingFor(c.ctx, callerOf(c.ctx, c.peer), digest, size); staged != nil {
			return c.beginStaged(u, staged)
		}
	}
	outcome, file, path, ref := c.prepare(u)
	w.mu.Lock()
	if outcome == "present" {
		w.unlink(u, false)
		stored := api.Stored{Digest: digest, Size: ref.Size, Evidence: api.EvidenceNamed}
		var saveErr error
		if w.records[key] == rec {
			rec.stored, rec.expires = &stored, w.now().Add(RequestRetention)
			saveErr = savedIdentities(w.saveLocked())
		}
		w.mu.Unlock()
		w.expiry.note(RequestRetention)
		w.failed(saveErr)
		return api.BeginResult{Outcome: api.BeginOutcomePresent, Stored: &stored, Limit: w.limit}, nil
	}
	if outcome == "" && (w.closed || w.uploads[u.handle] != u || c.ctx.Err() != nil) {
		outcome = "unavailable"
	}
	if outcome != "" {
		var saveErr error
		if w.unlink(u, true) {
			saveErr = savedIdentities(w.saveLocked())
		}
		w.mu.Unlock()
		w.failed(saveErr)
		if file != nil {
			w.failed(errors.Join(closeStaged(path, file.Close()), unstage(w.store, u.existing, path, ref)))
		}
		if outcome == "unavailable" {
			return unavailable, nil
		}
		return result(beginOutcome(outcome))
	}
	u.mu.Lock()
	u.file, u.path, u.ref, u.sum, u.ready = file, path, ref, sha256.New(), true
	u.expires = w.now().Add(IdleLifetime)
	u.mu.Unlock()
	w.expiry.note(IdleLifetime)
	w.mu.Unlock()
	return api.BeginResult{Outcome: api.BeginOutcomeStarted, Upload: &api.Upload{Handle: u.handle, Digest: digest, Size: size}, Limit: w.limit}, nil
}

// syncFound flushes the folder of an object the store already holds before
// the writer reports it. A commit whose folder flush failed leaves its object
// findable, and its name reaches the disk here. Tests replace it.
var syncFound = cas.SyncDir

// prepare runs trusted provider callbacks outside the writer mutex. It stages
// in a reservation of this upload's own, which Find never reports and no
// other writer of the digest can truncate or remove (STO-W17). An upload that
// must prove its bytes stages an object already stored in a possession file
// beside the writer's records instead (STO-W6).
func (c writeReceiver) prepare(u *upload) (string, *os.File, string, storage.Ref) {
	store := c.writers.store
	if found, ok := store.Find(u.digest); ok {
		return c.prepareFound(u, found)
	}
	ref, e := store.Reserve(u.digest, u.size)
	if errors.Is(e, storage.ErrReadOnly) {
		return "unsupported", nil, "", storage.Ref{}
	}
	if e != nil || ref.Digest != u.digest {
		return "unavailable", nil, "", storage.Ref{}
	}
	path := store.Path(ref)
	if found, ok := store.Find(u.digest); ok && store.Path(found) == path {
		// The digest was committed while this upload reserved it.
		return c.prepareFound(u, found)
	}
	failed := func(outcome string) (string, *os.File, string, storage.Ref) {
		c.writers.failed(unstage(store, false, path, ref))
		return outcome, nil, "", storage.Ref{}
	}
	if path == "" || !filepath.IsAbs(path) {
		return failed("unsupported")
	}
	if before, e := os.Lstat(path); e != nil || !before.Mode().IsRegular() {
		return failed("unavailable")
	}
	// The reservation is new and empty; it opens without truncation.
	f, e := os.OpenFile(path, os.O_RDWR, 0)
	if e != nil {
		return failed("unavailable")
	}
	info, e := f.Stat()
	after, le := os.Lstat(path)
	if e != nil || le != nil || !info.Mode().IsRegular() || !os.SameFile(info, after) || info.Size() != 0 {
		c.writers.failed(closeStaged(path, f.Close()))
		return failed("unavailable")
	}
	return "", f, path, ref
}

// prepareFound answers an object the store already holds: present, or a
// possession file when the upload must prove its bytes (STO-W6).
func (c writeReceiver) prepareFound(u *upload, found storage.Ref) (string, *os.File, string, storage.Ref) {
	store := c.writers.store
	if !u.requireBytes {
		if syncFound(filepath.Dir(store.Path(found))) != nil {
			return "unavailable", nil, "", storage.Ref{}
		}
		return "present", nil, "", found
	}
	f, e := os.CreateTemp(filepath.Dir(c.writers.recordPath), possessionPattern)
	if e != nil {
		return "unavailable", nil, "", storage.Ref{}
	}
	u.existing = true
	return "", f, f.Name(), found
}

func (c writeReceiver) find(handle string) (*upload, string) {
	w := c.writers
	w.sweep()
	w.mu.Lock()
	defer w.mu.Unlock()
	u := w.uploads[handle]
	if u == nil || !u.ready {
		return nil, "gap"
	}
	if !ownsScope(c.ctx, c.scope, u.scope) {
		return nil, "forbidden"
	}
	return u, ""
}

func (c writeReceiver) Append(handle string, offset int64, data []byte) (api.AppendResult, error) {
	result := func(s api.AppendOutcome, received int64) (api.AppendResult, error) {
		return api.AppendResult{Outcome: s, Received: received}, nil
	}
	if offset < 0 || len(data) < 1 || len(data) > int(api.MaxAppendBytes) || len(handle) > 128 {
		return result(api.AppendOutcomeInvalid, 0)
	}
	if c.scope == "" {
		return result(api.AppendOutcomeForbidden, 0)
	}
	u, status := c.find(handle)
	if u == nil {
		return result(appendOutcome(status), 0)
	}
	if status := c.authorization(u.digest, WriteCall{Stage: WriteAppend, Size: u.size}); status != "" {
		return result(appendOutcome(status), 0)
	}
	w := c.writers
	w.mu.Lock()
	if w.uploads[handle] != u {
		w.mu.Unlock()
		return result(api.AppendOutcomeGap, 0)
	}
	u.expires = w.now().Add(IdleLifetime)
	w.mu.Unlock()
	w.expiry.note(IdleLifetime)
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.done || u.file == nil && u.staged == nil {
		return result(api.AppendOutcomeGap, 0)
	}
	if offset != u.received {
		return result(api.AppendOutcomeOutOfOrder, u.received)
	}
	if int64(len(data)) > u.size-u.received {
		return result(api.AppendOutcomeTooLarge, u.received)
	}
	if c.ctx.Err() != nil {
		w.failed(appendEnded(c.ctx, u.digest, offset, u.size, w.now()))
		return result(api.AppendOutcomeUnavailable, 0)
	}
	var n int
	var e error
	if u.staged != nil {
		n, e = u.staged.Write(data)
	} else {
		n, e = u.file.WriteAt(data, offset)
	}
	if e == nil && n == len(data) {
		// A hash.Hash write does not fail. Checking it keeps the digest and the
		// staged length in step with the same cleanup as a failed write.
		_, e = u.sum.Write(data)
	}
	if e != nil || n != len(data) {
		// A failed write leaves staged length uncertain. Discard the bytes; the
		// identity stays unfinished and a later Begin starts again.
		var cleanup error
		if u.staged != nil {
			cleanup = u.staged.Discard()
			u.staged = nil
		} else {
			cleanup = errors.Join(closeStaged(u.path, u.file.Close()), unstage(w.store, u.existing, u.path, u.ref))
			u.file = nil
		}
		u.done = true
		w.mu.Lock()
		w.unlink(u, false)
		w.mu.Unlock()
		if e == nil {
			e = io.ErrShortWrite
		}
		w.failed(errors.Join(fmt.Errorf("storage: append of %s at %d of %d unavailable: staged write: %w", u.digest, offset, u.size, e), cleanup))
		return result(api.AppendOutcomeUnavailable, 0)
	}
	if missing := HeadBytes - len(u.head); missing > 0 {
		u.head = append(u.head, data[:min(missing, len(data))]...)
	}
	u.received += int64(n)
	u.written.Store(u.received)
	return result(api.AppendOutcomeAccepted, u.received)
}

func (c writeReceiver) Commit(handle string) (api.CommitResult, error) {
	result := func(s api.CommitOutcome) (api.CommitResult, error) { return api.CommitResult{Outcome: s}, nil }
	if len(handle) > 128 {
		return result(api.CommitOutcomeGap)
	}
	if c.scope == "" {
		return result(api.CommitOutcomeForbidden)
	}
	u, status := c.find(handle)
	if u == nil {
		return result(commitOutcome(status))
	}
	if status := c.authorization(u.digest, WriteCall{Stage: WriteCommit, Size: u.size}); status != "" {
		return result(commitOutcome(status))
	}
	w := c.writers
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.done || u.file == nil && u.staged == nil {
		return result(api.CommitOutcomeGap)
	}
	if u.received != u.size {
		return api.CommitResult{Outcome: api.CommitOutcomeIncomplete, Received: u.received}, nil
	}
	if c.ctx.Err() != nil {
		return result(api.CommitOutcomeUnavailable)
	}
	// A started Commit finishes once whether or not its caller still waits:
	// a cut here would drop the whole staged upload.
	c.ctx = context.WithoutCancel(c.ctx)
	drop := func(outcome string, forget bool) (api.CommitResult, error) {
		var cleanup error
		if u.staged != nil || u.path == "" {
			if u.staged != nil {
				cleanup = u.staged.Discard()
				u.staged = nil
			}
		} else {
			var closeErr error
			if u.file != nil {
				closeErr = closeStaged(u.path, u.file.Close())
				u.file = nil
			}
			cleanup = errors.Join(closeErr, unstage(w.store, u.existing, u.path, u.ref))
		}
		u.done = true
		w.mu.Lock()
		var saveErr error
		if w.unlink(u, forget) && !w.closed {
			saveErr = savedIdentities(w.saveLocked())
		}
		w.mu.Unlock()
		w.failed(errors.Join(cleanup, saveErr))
		return result(commitOutcome(outcome))
	}
	if contentdigest.Hex(u.sum.Sum(nil)) != u.digest {
		return drop("mismatch", true)
	}
	// The verified bytes are decided once more before anything is recorded or
	// published (STO-W11). A refusal keeps the upload to its idle expiry, as a
	// refusal before verification does.
	existing := u.existing
	if !existing {
		_, existing = w.store.Find(u.digest)
	}
	if status := c.authorization(u.digest, WriteCall{Stage: WritePublish, Size: u.size, Head: append([]byte(nil), u.head...), Existing: existing}); status != "" {
		return result(commitOutcome(status))
	}
	if u.staged != nil {
		return c.commitStaged(u, drop)
	}
	if e := u.file.Sync(); e != nil {
		return drop("unavailable", false)
	}
	var publishedFile string
	if archiveWriteOf(c.ctx) != nil {
		// Publication moves this staging file within the ContentStore.
		key, err := archiveStagedKey(c.ctx, u.file)
		if err != nil || key == "" {
			failed, cleanup := drop("unavailable", true)
			return failed, errors.Join(cleanup, errors.New("storage: archive staging has no persistent native file key"), err)
		}
		publishedFile = key
	}
	if e := u.file.Close(); e != nil {
		u.file = nil
		return drop("unavailable", false)
	}
	u.file = nil
	stored := api.Stored{Digest: u.digest, Size: u.size, Evidence: api.EvidenceHashed}
	// Record the committed result before publishing. A retry after a completed
	// publish then reads committed even if no later save succeeds. A recorded
	// result whose content never became findable is demoted here or at startup.
	w.mu.Lock()
	rec := w.records[u.key]
	if w.closed || rec == nil || rec.handle != u.handle {
		w.mu.Unlock()
		return drop("unavailable", false)
	}
	previous := rec.expires
	rec.stored, rec.expires, rec.publishedFile = &stored, w.now().Add(RequestRetention), publishedFile
	if err := w.saveUnlocking(); err != nil {
		rec.stored, rec.expires, rec.publishedFile = nil, previous, ""
		w.mu.Unlock()
		return drop("unavailable", false)
	}
	w.mu.Unlock()
	var published bool
	if u.existing {
		// The proved bytes are the stored object's; nothing new is published,
		// and the possession file goes (STO-W6).
		w.failed(removeStaged(u.path))
		found, ok := w.store.Find(u.digest)
		published = ok && found.Digest == u.digest && syncFound(filepath.Dir(w.store.Path(found))) == nil
	} else {
		published = w.store.Commit(u.ref) == nil
		if published {
			found, ok := w.store.Find(u.digest)
			published = ok && found.Digest == u.digest
		}
	}
	if !published {
		w.mu.Lock()
		var saveErr error
		if w.records[u.key] == rec && rec.stored == &stored {
			rec.stored, rec.expires, rec.publishedFile = nil, previous, ""
			if !w.closed {
				saveErr = savedIdentities(w.saveLocked())
			}
		}
		w.mu.Unlock()
		w.failed(saveErr)
		return drop("unavailable", false)
	}
	// The program's bytes count the object before the upload leaves the
	// live set, so its budget never misses both (STO-W15).
	if binding := nativeBindingOf(c.ctx); w.guard != nil && binding != nil {
		w.failed(w.guard.record(w.store, u.digest, binding.owner))
	}
	u.done = true
	w.mu.Lock()
	w.unlink(u, false)
	committed := w.onCommitted
	w.mu.Unlock()
	if committed != nil && !u.existing {
		committed(u.digest, u.size)
	}
	return api.CommitResult{Outcome: api.CommitOutcomeCommitted, Stored: &stored}, nil
}

func (c writeReceiver) Abort(handle string) (api.AbortResult, error) {
	if c.scope == "" {
		return api.AbortResult{Outcome: api.AbortOutcomeForbidden}, nil
	}
	u, status := c.find(handle)
	if u == nil {
		return api.AbortResult{Outcome: abortOutcome(status)}, nil
	}
	w := c.writers
	w.mu.Lock()
	if w.uploads[handle] != u {
		w.mu.Unlock()
		return api.AbortResult{Outcome: api.AbortOutcomeGap}, nil
	}
	var saveErr error
	if w.unlink(u, true) && !w.closed {
		saveErr = savedIdentities(w.saveLocked())
	}
	w.mu.Unlock()
	w.failed(errors.Join(saveErr, u.discard(w.store)))
	return api.AbortResult{Outcome: api.AbortOutcomeAborted}, nil
}

// appendEnded names why an append's call ended before its bytes were
// written: the cause the caller's context carries and how far its deadline
// lay from the call.
func appendEnded(ctx context.Context, digest string, offset, size int64, now time.Time) error {
	limit := "no deadline"
	if d, ok := ctx.Deadline(); ok {
		limit = fmt.Sprintf("deadline %s ago", now.Sub(d).Round(time.Millisecond))
	}
	return fmt.Errorf("storage: append of %s at %d of %d unavailable: the call ended (%s): %w", digest, offset, size, limit, context.Cause(ctx))
}
