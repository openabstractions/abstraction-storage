package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"

	identity "github.com/openabstractions/abstraction-identity"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
)

// Staging is a request input profile's own staging and store for one
// upload. The writer appends the accepted bytes to it in order, decides the
// verified bytes at WritePublish as it does for its own staging, and then
// calls Publish once. Discard ends an upload that will not publish.
type Staging interface {
	io.Writer
	// Publish keeps the verified bytes. head is the WritePublish head.
	// inStore reports that the bytes went to the writer's own store, where
	// the change journal and the write guard count them.
	Publish(ctx context.Context, head []byte) (inStore bool, err error)
	Discard() error
}

// ErrPublishRefused is a Publish refused by the caller's rights: Commit
// answers forbidden. Every other Publish failure answers unavailable.
var ErrPublishRefused = errors.New("storage: publish refused")

// identityKeeper is a Staging that keeps the committed result of a request
// identity with the object itself. For the bytes head names, the writer
// then records no committed result among its bounded request records and
// forgets the identity once Publish succeeds; a later Begin of it starts a
// new upload.
type identityKeeper interface {
	KeepsIdentity(head []byte) bool
}

// StagingFor picks the staging of an upload a policy admitted only on proof
// of its bytes (ErrRequireBytes). Nil keeps the writer's own staging.
type StagingFor func(ctx context.Context, peer *identity.Peer, digest string, size int64) Staging

// EnableStaging lets a request input profile bring its own staging and store.
// Configure it after EnableWriter and before Serve. Without it every upload
// stages in the writer's own store.
func (h *Component) EnableStaging(staging StagingFor) error {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()
	if h.serving || h.ctx.Err() != nil || h.writers == nil || h.writers.staging != nil || staging == nil {
		return errors.New("storage: configure staging once, after the writer and before Serve")
	}
	h.writers.staging = staging
	return nil
}

// beginStaged starts an upload in a profile's own staging. The identity is
// already durable; the caller holds no lock.
func (c writeReceiver) beginStaged(u *upload, staged Staging) (api.BeginResult, error) {
	w := c.writers
	w.mu.Lock()
	if w.closed || w.uploads[u.handle] != u || c.ctx.Err() != nil {
		var saveErr error
		if w.unlink(u, true) {
			saveErr = savedIdentities(w.saveLocked())
		}
		w.mu.Unlock()
		w.failed(errors.Join(saveErr, staged.Discard()))
		return api.BeginResult{Outcome: api.BeginOutcomeUnavailable}, nil
	}
	u.mu.Lock()
	u.staged, u.sum, u.ready = staged, sha256.New(), true
	u.expires = w.now().Add(IdleLifetime)
	u.mu.Unlock()
	w.expiry.note(IdleLifetime)
	w.mu.Unlock()
	return api.BeginResult{Outcome: api.BeginOutcomeStarted, Upload: &api.Upload{Handle: u.handle, Digest: u.digest, Size: u.size}, Limit: w.limit}, nil
}

// commitStaged publishes verified bytes through the profile's own staging.
// The committed result is recorded first, as for the writer's own staging,
// and withdrawn when the staging does not publish. The caller holds u.mu.
func (c writeReceiver) commitStaged(u *upload, drop func(string, bool) (api.CommitResult, error)) (api.CommitResult, error) {
	w := c.writers
	stored := api.Stored{Digest: u.digest, Size: u.size, Evidence: api.EvidenceHashed}
	if keeper, ok := u.staged.(identityKeeper); ok && keeper.KeepsIdentity(u.head) {
		return c.commitKept(u, stored, drop)
	}
	w.mu.Lock()
	rec := w.records[u.key]
	if w.closed || rec == nil || rec.handle != u.handle {
		w.mu.Unlock()
		return drop("unavailable", false)
	}
	previous := rec.expires
	rec.stored, rec.expires = &stored, w.now().Add(RequestRetention)
	if err := w.saveLocked(); err != nil {
		rec.stored, rec.expires = nil, previous
		w.mu.Unlock()
		return drop("unavailable", false)
	}
	w.mu.Unlock()
	staged := u.staged
	u.staged = nil
	inStore, err := staged.Publish(c.ctx, append([]byte(nil), u.head...))
	if err != nil {
		w.failed(err)
		w.mu.Lock()
		var saveErr error
		if w.records[u.key] == rec && rec.stored == &stored {
			rec.stored, rec.expires = nil, previous
			if !w.closed {
				saveErr = savedIdentities(w.saveLocked())
			}
		}
		w.mu.Unlock()
		w.failed(errors.Join(saveErr, staged.Discard()))
		if errors.Is(err, ErrPublishRefused) {
			return drop("forbidden", false)
		}
		return drop("unavailable", false)
	}
	if binding := nativeBindingOf(c.ctx); inStore && w.guard != nil && binding != nil {
		w.failed(w.guard.record(w.store, u.digest, binding.owner))
	}
	u.done = true
	w.mu.Lock()
	w.unlink(u, false)
	committed := w.onCommitted
	w.mu.Unlock()
	if committed != nil && inStore {
		committed(u.digest, u.size)
	}
	return api.CommitResult{Outcome: api.CommitOutcomeCommitted, Stored: &stored}, nil
}

// commitKept publishes through a staging that keeps the identity's result
// with the object: the shared request record is forgotten once it
// publishes. The caller holds u.mu.
func (c writeReceiver) commitKept(u *upload, stored api.Stored, drop func(string, bool) (api.CommitResult, error)) (api.CommitResult, error) {
	w := c.writers
	staged := u.staged
	u.staged = nil
	if _, err := staged.Publish(c.ctx, append([]byte(nil), u.head...)); err != nil {
		w.failed(errors.Join(err, staged.Discard()))
		return drop("unavailable", true)
	}
	u.done = true
	w.mu.Lock()
	var saveErr error
	if w.unlink(u, true) && !w.closed {
		saveErr = savedIdentities(w.saveLocked())
	}
	w.mu.Unlock()
	w.failed(saveErr)
	return api.CommitResult{Outcome: api.CommitOutcomeCommitted, Stored: &stored}, nil
}

// RoomMaker frees about need bytes of a staging profile's own objects for
// the calling peer before the writer refuses an upload for want of disk
// space. It never frees an object a running request names or reads.
type RoomMaker func(ctx context.Context, peer *identity.Peer, need int64)

// EnableRoom lets a staging profile make room before the writer refuses an
// upload at the disk's floor. Configure it after EnableStaging and
// before Serve.
func (h *Component) EnableRoom(room RoomMaker) error {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()
	if h.serving || h.ctx.Err() != nil || h.writers == nil || h.writers.staging == nil || h.writers.room != nil || room == nil {
		return errors.New("storage: configure room once, after staging and before Serve")
	}
	h.writers.room = room
	return nil
}

// makeRoomLocked asks the staging profile to free what an upload of size
// lacks under the floor, then admits the upload again. The writer mutex is
// released while the profile frees and held again on return; the upload is
// admitted only if nothing it was admitted on changed meanwhile.
func (c writeReceiver) makeRoomLocked(key string, rec *requestRecord, busyKey, digest string, size int64) bool {
	w := c.writers
	if w.room == nil && w.hooks.Room == nil {
		return false
	}
	free, floor, ok := w.roomLocked()
	if !ok {
		return false
	}
	need := size - (free - floor)
	w.mu.Unlock()
	w.roomFor(c.ctx, callerOf(c.ctx, c.peer), need)
	w.mu.Lock()
	if w.closed || c.ctx.Err() != nil || w.records[key] != rec || w.digests[busyKey] != nil {
		return false
	}
	perScope := 0
	for _, u := range w.uploads {
		if ownsScope(c.ctx, c.scope, u.scope) {
			perScope++
		}
	}
	if len(w.uploads) >= MaxUploads || perScope >= MaxUploadsPerScope || rec == nil && len(w.records) >= MaxRequestRecords {
		return false
	}
	return c.admitSpaceLocked(digest, size)
}
