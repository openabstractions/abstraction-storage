package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	casapi "github.com/openabstractions/abstraction-cas/go/api"
	identity "github.com/openabstractions/abstraction-identity"
	storage "github.com/openabstractions/abstraction-storage/go"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type countedStore struct {
	*storage.ContentStore
	finds, places atomic.Int32
	commits       atomic.Int32
	beforeCommit  func() error
}

func (s *countedStore) Commit(r storage.Ref) error {
	s.commits.Add(1)
	if s.beforeCommit != nil {
		if err := s.beforeCommit(); err != nil {
			return err
		}
	}
	return s.ContentStore.Commit(r)
}

// flakyRecords fails record writes while fail is set, as a full or failing
// state volume would.
type flakyRecords struct {
	casapi.Store
	fail   atomic.Bool
	writes atomic.Int64
	// hold, when set, makes the next write report on entered and wait for
	// the channel it receives.
	hold    atomic.Pointer[chan struct{}]
	entered chan struct{}
}

func (s *flakyRecords) Write(path string, base casapi.Value, data []byte) error {
	s.writes.Add(1)
	if held := s.hold.Swap(nil); held != nil {
		s.entered <- struct{}{}
		<-*held
	}
	if s.fail.Load() {
		return errors.New("record volume unavailable")
	}
	return s.Store.Write(path, base, data)
}

func (s *countedStore) Find(d string) (storage.Ref, bool) {
	s.finds.Add(1)
	return s.ContentStore.Find(d)
}
func (s *countedStore) Place(d string, n int64) (storage.Ref, error) {
	s.places.Add(1)
	return s.ContentStore.Place(d, n)
}

// Reserve counts as a placement: both are the provider's staging effect.
func (s *countedStore) Reserve(d string, n int64) (storage.Ref, error) {
	s.places.Add(1)
	return s.ContentStore.Reserve(d, n)
}

type writerCase struct {
	w           *writers
	c           writeReceiver
	store       *countedStore
	allowed     *atomic.Bool
	online      *atomic.Bool
	root        string
	limit       int64
	records     string
	recordStore *flakyRecords
}

func newWriterCase(t *testing.T, limit int64) writerCase {
	t.Helper()
	root := t.TempDir()
	content, err := storage.NewContentStore("fixture", root)
	if err != nil {
		t.Fatal(err)
	}
	store := &countedStore{ContentStore: content}
	var allowed, online atomic.Bool
	allowed.Store(true)
	online.Store(true)
	k := writerCase{store: store, allowed: &allowed, online: &online, root: root, limit: limit, records: filepath.Join(t.TempDir(), "writer-records.json"), recordStore: &flakyRecords{Store: casapi.BoundedFileStore{MaxBytes: MaxRecordFileBytes}}}
	k.restart(t, time.Now)
	return k
}

// restart constructs a new writer lifetime over the same provider and records.
// The previous lifetime is abandoned without close, as after a crash.
func (k *writerCase) restart(t *testing.T, now func() time.Time) {
	t.Helper()
	if k.w != nil {
		// Process exit closes file handles and leaves staged bytes in place.
		k.w.mu.Lock()
		for _, u := range k.w.uploads {
			u.mu.Lock()
			if u.file != nil {
				u.file.Close()
				u.file = nil
			}
			u.mu.Unlock()
		}
		k.w.mu.Unlock()
	}
	w, err := newWriters(k.store, func(ctx context.Context, _ *identity.Peer, _ string) error {
		if !k.online.Load() {
			return ErrPolicyUnavailable
		}
		if !k.allowed.Load() {
			return errors.New("write denied")
		}
		return ctx.Err()
	}, k.limit, k.recordStore, k.records, now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.close)
	k.w, k.c = w, writeReceiver{writers: w, scope: "account-program", ctx: context.Background()}
}

// stopOwners rewrites every owner record under root to name a process that
// no longer runs, as a crashed writer's records do after a restart.
func stopOwners(t *testing.T, root string) {
	t.Helper()
	records, _ := filepath.Glob(filepath.Join(root, "incoming", "*.owner"))
	for _, path := range records {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var o map[string]any
		if err := json.Unmarshal(data, &o); err != nil {
			t.Fatal(err)
		}
		o["birth"] = "stopped"
		if data, err = json.Marshal(o); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func named(body []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(body)) }

// staging is the path of the digest's reservation, or a path that does not
// exist when the digest has none. Each upload reserves under a name of its
// own (STO-W17).
func (k writerCase) staging(digest string) string {
	matches, _ := filepath.Glob(filepath.Join(k.root, "incoming", "sha256-"+digest[7:]+".*"))
	for _, m := range matches {
		if !strings.HasSuffix(m, ".owner") {
			return m
		}
	}
	return filepath.Join(k.root, "incoming", "sha256-"+digest[7:])
}

func (k writerCase) blobs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(k.root, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func (k writerCase) put(t *testing.T, handle string, body []byte, from int) {
	t.Helper()
	for offset := from; offset < len(body); {
		end := min(offset+MaxAppendBytes, len(body))
		r, _ := k.c.Append(handle, int64(offset), body[offset:end])
		if r.Outcome.String() != "accepted" || r.Received != int64(end) {
			t.Fatalf("append %d: %+v", offset, r)
		}
		offset = end
	}
}

func TestWriterCommitIsAtomicAndIdempotent(t *testing.T) {
	k := newWriterCase(t, 1<<20)
	body := bytes.Repeat([]byte("atomic-bytes"), 12000)
	digest := named(body)
	request := strings.Repeat("r", 32)
	begun, _ := k.c.Begin(request, digest, int64(len(body)))
	if begun.Outcome.String() != "started" || begun.Upload == nil || begun.Limit != 1<<20 {
		t.Fatal(begun)
	}
	handle := begun.Upload.Handle
	first, _ := k.c.Append(handle, 0, body[:MaxAppendBytes])
	if first.Outcome.String() != "accepted" {
		t.Fatal(first)
	}
	if _, ok := k.store.ContentStore.Find(digest); ok {
		t.Fatal("staged bytes are findable")
	}
	retried, _ := k.c.Begin(request, digest, int64(len(body)))
	if retried.Outcome.String() != "started" || retried.Upload.Handle != handle || retried.Upload.Received != MaxAppendBytes {
		t.Fatalf("lost Begin reply retry %+v", retried)
	}
	skipped, _ := k.c.Append(handle, 0, body[:10])
	if skipped.Outcome.String() != "out_of_order" || skipped.Received != MaxAppendBytes {
		t.Fatal(skipped)
	}
	early, _ := k.c.Commit(handle)
	if early.Outcome.String() != "incomplete" || early.Received != MaxAppendBytes {
		t.Fatal(early)
	}
	k.put(t, handle, body, MaxAppendBytes)
	over, _ := k.c.Append(handle, int64(len(body)), []byte("x"))
	if over.Outcome.String() != "too_large" || over.Received != int64(len(body)) {
		t.Fatal(over)
	}
	committed, _ := k.c.Commit(handle)
	if committed.Outcome.String() != "committed" || committed.Stored == nil || committed.Stored.Evidence.String() != "hashed" || committed.Stored.Size != int64(len(body)) {
		t.Fatal(committed)
	}
	ref, ok := k.store.ContentStore.Find(digest)
	if !ok {
		t.Fatal("committed content not findable")
	}
	if got, err := os.ReadFile(k.store.Path(ref)); err != nil || !bytes.Equal(got, body) {
		t.Fatal("committed bytes differ", err)
	}
	again, _ := k.c.Commit(handle)
	if again.Outcome.String() != "gap" {
		t.Fatal(again)
	}
	duplicate, _ := k.c.Begin(request, digest, int64(len(body)))
	if duplicate.Outcome.String() != "committed" || duplicate.Stored.Evidence.String() != "hashed" {
		t.Fatal(duplicate)
	}
	conflict, _ := k.c.Begin(request, named([]byte("other")), 5)
	if conflict.Outcome.String() != "conflict" {
		t.Fatal(conflict)
	}
	resized, _ := k.c.Begin(request, digest, 1)
	if resized.Outcome.String() != "conflict" {
		t.Fatal(resized)
	}
	present, _ := k.c.Begin(strings.Repeat("p", 32), digest, int64(len(body)))
	if present.Outcome.String() != "present" || present.Stored.Evidence.String() != "named" {
		t.Fatal(present)
	}
	if k.blobs(t) != 1 {
		t.Fatal("duplicate objects")
	}
	if _, err := os.Stat(k.staging(digest)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("staging remains after commit", err)
	}
}

func TestWriterRefusalsHaveNoEffects(t *testing.T) {
	k := newWriterCase(t, 100)
	body := []byte("authorized bytes")
	digest := named(body)
	request := strings.Repeat("a", 16)
	for _, bad := range []struct {
		request, digest string
		size            int64
	}{{"short", digest, 1}, {strings.Repeat("a", 129), digest, 1}, {strings.Repeat("a", 15) + "/", digest, 1}, {request, "sha256:AB", 1}, {request, digest, -1}} {
		if r, _ := k.c.Begin(bad.request, bad.digest, bad.size); r.Outcome.String() != "invalid" {
			t.Fatal(bad, r)
		}
	}
	k.allowed.Store(false)
	if r, _ := k.c.Begin(request, digest, int64(len(body))); r.Outcome.String() != "forbidden" || r.Limit != 0 {
		t.Fatal(r)
	}
	k.allowed.Store(true)
	k.online.Store(false)
	if r, _ := k.c.Begin(request, digest, int64(len(body))); r.Outcome.String() != "unavailable" {
		t.Fatal(r)
	}
	k.online.Store(true)
	anonymous := k.c
	anonymous.scope = ""
	if r, _ := anonymous.Begin(request, digest, int64(len(body))); r.Outcome.String() != "forbidden" {
		t.Fatal(r)
	}
	if r, _ := k.c.Begin(request, digest, 101); r.Outcome.String() != "too_large" || r.Limit != 100 {
		t.Fatal(r)
	}
	if k.store.finds.Load() != 0 || k.store.places.Load() != 0 {
		t.Fatal("refused Begin reached provider")
	}
	begun, _ := k.c.Begin(request, digest, int64(len(body)))
	if begun.Outcome.String() != "started" {
		t.Fatal(begun)
	}
	handle := begun.Upload.Handle
	if r, _ := k.c.Append(handle, 0, body[:5]); r.Outcome.String() != "accepted" {
		t.Fatal(r)
	}
	foreign := k.c
	foreign.scope = "another-program"
	if a, _ := foreign.Append(handle, 5, body[5:]); a.Outcome.String() != "forbidden" {
		t.Fatal(a)
	}
	if c, _ := foreign.Commit(handle); c.Outcome.String() != "forbidden" {
		t.Fatal(c)
	}
	if a, _ := foreign.Abort(handle); a.Outcome.String() != "forbidden" {
		t.Fatal(a)
	}
	if b, _ := foreign.Begin(request, digest, int64(len(body))); b.Outcome.String() != "busy" {
		t.Fatal("same digest by another scope", b)
	}
	k.allowed.Store(false)
	if a, _ := k.c.Append(handle, 5, body[5:]); a.Outcome.String() != "forbidden" {
		t.Fatal(a)
	}
	if info, err := os.Stat(k.staging(digest)); err != nil || info.Size() != 5 {
		t.Fatal("revoked append staged bytes", err)
	}
	k.allowed.Store(true)
	k.put(t, handle, body, 5)
	k.allowed.Store(false)
	if c, _ := k.c.Commit(handle); c.Outcome.String() != "forbidden" {
		t.Fatal(c)
	}
	if _, ok := k.store.ContentStore.Find(digest); ok {
		t.Fatal("revoked commit became visible")
	}
	if a, _ := k.c.Abort(handle); a.Outcome.String() != "aborted" {
		t.Fatal("abort after revocation", a)
	}
	if _, err := os.Stat(k.staging(digest)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("aborted staging remains", err)
	}
	if a, _ := k.c.Append(handle, 0, body); a.Outcome.String() != "gap" {
		t.Fatal(a)
	}
	k.allowed.Store(true)
	if again, _ := k.c.Begin(request, digest, int64(len(body))); again.Outcome.String() != "started" || again.Upload.Received != 0 {
		t.Fatal("aborted identity is reusable", again)
	}
}

func TestWriterIdentitySurvivesRestartWithinRetention(t *testing.T) {
	k := newWriterCase(t, 1<<20)
	body := []byte("committed before restart")
	digest := named(body)
	committed := strings.Repeat("c", 24)
	begun, _ := k.c.Begin(committed, digest, int64(len(body)))
	k.put(t, begun.Upload.Handle, body, 0)
	if r, _ := k.c.Commit(begun.Upload.Handle); r.Outcome.String() != "committed" {
		t.Fatal(r)
	}
	partial := []byte("interrupted before restart")
	partialDigest := named(partial)
	unfinished := strings.Repeat("u", 24)
	started, _ := k.c.Begin(unfinished, partialDigest, int64(len(partial)))
	if r, _ := k.c.Append(started.Upload.Handle, 0, partial[:6]); r.Outcome.String() != "accepted" {
		t.Fatal(r)
	}
	if _, err := os.Stat(k.staging(partialDigest)); err != nil {
		t.Fatal("staging missing before crash", err)
	}
	other := named([]byte("different content"))

	// Crash: the old lifetime is never closed and its staging remains. The
	// restarted process opens the store, which removes the stopped writer's
	// partial reservation (STO-W9, STO-W18).
	restarted := time.Now()
	k.restart(t, func() time.Time { return restarted })
	stopOwners(t, k.root)
	reopened, err := storage.NewContentStore("fixture", k.root)
	if err != nil {
		t.Fatal(err)
	}
	k.store.ContentStore = reopened
	if _, err := os.Stat(k.staging(partialDigest)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("restart left staging of an unfinished upload", err)
	}
	places := k.store.places.Load()
	if r, _ := k.c.Begin(committed, other, 17); r.Outcome.String() != "conflict" {
		t.Fatal("changed content under a committed identity after restart", r)
	}
	if r, _ := k.c.Begin(unfinished, other, 17); r.Outcome.String() != "conflict" {
		t.Fatal("changed content under an unfinished identity after restart", r)
	}
	if k.store.places.Load() != places {
		t.Fatal("conflict reached provider placement")
	}
	again, _ := k.c.Begin(committed, digest, int64(len(body)))
	if again.Outcome.String() != "committed" || again.Stored.Evidence.String() != "hashed" || again.Stored.Size != int64(len(body)) {
		t.Fatal("committed identity lost its result", again)
	}
	resumed, _ := k.c.Begin(unfinished, partialDigest, int64(len(partial)))
	if resumed.Outcome.String() != "started" || resumed.Upload.Received != 0 {
		t.Fatal("unfinished identity did not restart its upload", resumed)
	}
	k.put(t, resumed.Upload.Handle, partial, 0)
	if r, _ := k.c.Commit(resumed.Upload.Handle); r.Outcome.String() != "committed" {
		t.Fatal(r)
	}

	// Past retention the identity is forgotten and may name new content.
	k.restart(t, func() time.Time { return restarted.Add(RequestRetention + time.Second) })
	if r, _ := k.c.Begin(committed, other, 17); r.Outcome.String() != "started" {
		t.Fatal("expired identity still refused", r)
	}

	// Another writer of the record file fences this lifetime.
	if err := os.WriteFile(k.records, []byte(`{"profile":"`+RecordProfile+`","records":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	places = k.store.places.Load()
	if r, _ := k.c.Begin(strings.Repeat("f", 24), named([]byte("fenced")), 6); r.Outcome.String() != "unavailable" || k.store.places.Load() != places {
		t.Fatal("record file changed by another owner was overwritten", r)
	}

	// A malformed record file refuses the lifetime instead of forgetting identities.
	if err := os.WriteFile(k.records, []byte(`{"profile":"`+RecordProfile+`","records":[{"scope":"s"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := newWriters(k.store, k.w.policy, k.limit, casapi.BoundedFileStore{MaxBytes: MaxRecordFileBytes}, k.records, time.Now); err == nil {
		t.Fatal("malformed writer records accepted")
	}
}

func TestWriterRecordsCommitIntentBeforePublishing(t *testing.T) {
	k := newWriterCase(t, 1<<20)
	upload := func(request string, body []byte) string {
		t.Helper()
		begun, _ := k.c.Begin(request, named(body), int64(len(body)))
		if begun.Outcome.String() != "started" {
			t.Fatal(begun)
		}
		k.put(t, begun.Upload.Handle, body, 0)
		return begun.Upload.Handle
	}

	// Record saves fail from the moment the provider publishes. The result was
	// recorded before publishing, so a restarted retry still reads committed.
	published := []byte("published while the record volume failed")
	handle := upload(strings.Repeat("p", 20), published)
	k.store.beforeCommit = func() error { k.recordStore.fail.Store(true); return nil }
	if r, _ := k.c.Commit(handle); r.Outcome.String() != "committed" {
		t.Fatal(r)
	}
	k.store.beforeCommit = nil
	k.recordStore.fail.Store(false)
	k.restart(t, time.Now)
	if r, _ := k.c.Begin(strings.Repeat("p", 20), named(published), int64(len(published))); r.Outcome.String() != "committed" || r.Stored.Evidence.String() != "hashed" {
		t.Fatal("published result degraded after restart", r)
	}

	// A failed intent save publishes nothing.
	unsaved := []byte("intent could not be recorded")
	handle = upload(strings.Repeat("s", 20), unsaved)
	commits := k.store.commits.Load()
	k.recordStore.fail.Store(true)
	if r, _ := k.c.Commit(handle); r.Outcome.String() != "unavailable" || k.store.commits.Load() != commits {
		t.Fatal("commit published without a recorded intent", r)
	}
	k.recordStore.fail.Store(false)
	if _, ok := k.store.ContentStore.Find(named(unsaved)); ok {
		t.Fatal("unrecorded commit became visible")
	}

	// A crash after the intent save and before publishing leaves a recorded
	// result with no content. Startup demotes it to an unfinished identity.
	crashed := []byte("intent recorded, publish never happened")
	handle = upload(strings.Repeat("x", 20), crashed)
	k.store.beforeCommit = func() error { k.recordStore.fail.Store(true); return errors.New("process ended") }
	if r, _ := k.c.Commit(handle); r.Outcome.String() != "unavailable" {
		t.Fatal(r)
	}
	k.store.beforeCommit = nil
	k.recordStore.fail.Store(false)
	k.restart(t, time.Now)
	if r, _ := k.c.Begin(strings.Repeat("x", 20), named(crashed), int64(len(crashed))); r.Outcome.String() != "started" || r.Upload.Received != 0 {
		t.Fatal("unpublished recorded result was reported", r)
	}
	if r, _ := k.c.Begin(strings.Repeat("x", 20), named(published), int64(len(published))); r.Outcome.String() != "conflict" {
		t.Fatal("demoted identity accepted different content", r)
	}
}

func TestWriterMismatchExpiryLimitsAndClose(t *testing.T) {
	k := newWriterCase(t, 1<<20)
	claimed := named([]byte("expected"))
	request := strings.Repeat("m", 20)
	begun, _ := k.c.Begin(request, claimed, 8)
	k.put(t, begun.Upload.Handle, []byte("tampered"), 0)
	if c, _ := k.c.Commit(begun.Upload.Handle); c.Outcome.String() != "mismatch" {
		t.Fatal(c)
	}
	if _, ok := k.store.ContentStore.Find(claimed); ok {
		t.Fatal("mismatch became visible")
	}
	if _, err := os.Stat(k.staging(claimed)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("mismatch staging remains", err)
	}
	if again, _ := k.c.Begin(request, claimed, 8); again.Outcome.String() != "started" {
		t.Fatal(again)
	}
	now := time.Now()
	k.w.mu.Lock()
	k.w.now = func() time.Time { return now }
	k.w.mu.Unlock()
	body := []byte("interrupted upload")
	digest := named(body)
	idle, _ := k.c.Begin(strings.Repeat("i", 20), digest, int64(len(body)))
	k.c.Append(idle.Upload.Handle, 0, body[:4])
	k.w.mu.Lock()
	k.w.now = func() time.Time { return now.Add(IdleLifetime + time.Second) }
	k.w.mu.Unlock()
	if a, _ := k.c.Append(idle.Upload.Handle, 4, body[4:]); a.Outcome.String() != "gap" {
		t.Fatal("expired upload", a)
	}
	if _, err := os.Stat(k.staging(digest)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("expired staging remains", err)
	}
	// Expiry also discarded the earlier restarted upload; this scope is empty.
	for i := 0; i < MaxUploadsPerScope; i++ {
		if r, _ := k.c.Begin(fmt.Sprintf("scope-limit-%08d", i), named([]byte{byte(i)}), 1); r.Outcome.String() != "started" {
			t.Fatal(i, r)
		}
	}
	// A fifth upload waits in line; a caller whose context ends first is
	// answered exhausted.
	ended, cancel := context.WithCancel(context.Background())
	waitThenEnd(t, cancel)
	over := k.c
	over.ctx = ended
	if r, _ := over.Begin("scope-limit-overflow", named([]byte("overflow")), 1); r.Outcome.String() != "exhausted" {
		t.Fatal(r)
	}
	k.w.close()
	if entries, err := os.ReadDir(filepath.Join(k.root, "incoming")); err != nil || len(entries) != 0 {
		t.Fatal("shutdown left staged uploads", len(entries), err)
	}
	if r, _ := k.c.Begin(strings.Repeat("z", 20), digest, 1); r.Outcome.String() != "unavailable" {
		t.Fatal(r)
	}
	if k.blobs(t) != 0 {
		t.Fatal("unexpected committed objects")
	}
}

// A writer reports an object the store already holds only after the
// object's folder flushed: a commit whose folder flush failed leaves its
// object findable, and the next writer that finds it makes its name durable.
func TestWriterFlushesAFoundObjectBeforePresent(t *testing.T) {
	k := newWriterCase(t, 100)
	body := []byte("bytes a failed flush left")
	digest := named(body)
	ref, err := k.store.ContentStore.Place(digest, int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(k.store.Path(ref), body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := k.store.ContentStore.Commit(ref); err != nil {
		t.Fatal(err)
	}
	var flushed []string
	saved := syncFound
	t.Cleanup(func() { syncFound = saved })
	syncFound = func(dir string) error {
		flushed = append(flushed, dir)
		return errors.New("injected folder flush failure")
	}
	refused, _ := k.c.Begin(strings.Repeat("u", 32), digest, int64(len(body)))
	if refused.Outcome.String() != "unavailable" {
		t.Fatalf("a found object whose folder did not flush answered %v", refused.Outcome)
	}
	found, _ := k.store.ContentStore.Find(digest)
	if len(flushed) != 1 || flushed[0] != filepath.Dir(k.store.Path(found)) {
		t.Fatalf("flushed %v, want the object's folder", flushed)
	}
	syncFound = saved
	present, _ := k.c.Begin(strings.Repeat("v", 32), digest, int64(len(body)))
	if present.Outcome.String() != "present" {
		t.Fatalf("a found object answered %v after its folder flushed", present.Outcome)
	}
}

// A Begin beyond the live uploads of its app waits in line and starts when
// one of them ends.
func TestWriterBeginWaitsForAPlace(t *testing.T) {
	k := newWriterCase(t, 100)
	var first string
	for i := 0; i < MaxUploadsPerScope; i++ {
		r, _ := k.c.Begin(fmt.Sprintf("place-in-line-%06d", i), named([]byte{byte(i)}), 1)
		if r.Outcome.String() != "started" {
			t.Fatal(i, r)
		}
		if i == 0 {
			first = r.Upload.Handle
		}
	}
	waiting := make(chan string, 1)
	go func() {
		r, _ := k.c.Begin("place-in-line-waiting", named([]byte("waiting")), 7)
		waiting <- r.Outcome.String()
	}()
	k.put(t, first, []byte{0}, 0)
	if r, _ := k.c.Commit(first); r.Outcome.String() != "committed" {
		t.Fatal(r)
	}
	select {
	case r := <-waiting:
		if r != "started" {
			t.Fatal(r)
		}
	case <-t.Context().Done():
		t.Fatal("the waiting Begin did not start when a place freed")
	}
}

// waitThenEnd ends a Begin's context once it waits in line for a place.
func waitThenEnd(t *testing.T, cancel context.CancelFunc) {
	old := beginWaiting
	beginWaiting = cancel
	t.Cleanup(func() { beginWaiting = old; cancel() })
}

// Three Begins wait in line; two places free, and the two oldest take them.
// The third waits on, and answers exhausted when its caller's time ends.
func TestWriterLineServesTheOldestFirst(t *testing.T) {
	k := newWriterCase(t, 100)
	var live []string
	for i := 0; i < MaxUploadsPerScope; i++ {
		r, _ := k.c.Begin(fmt.Sprintf("line-live-%010d", i), named([]byte{byte(i)}), 1)
		if r.Outcome.String() != "started" {
			t.Fatal(i, r)
		}
		live = append(live, r.Upload.Handle)
	}
	inLine := make(chan struct{})
	old := beginWaiting
	beginWaiting = func() { inLine <- struct{}{} }
	t.Cleanup(func() { beginWaiting = old })
	answers := make([]chan string, 3)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	for i := range answers {
		answers[i] = make(chan string, 1)
		c := k.c
		if i == 2 {
			c.ctx = ctx
		}
		go func() {
			r, _ := c.Begin(fmt.Sprintf("line-wait-%010d", i), named([]byte{byte(100 + i)}), 1)
			answers[i] <- r.Outcome.String()
		}()
		<-inLine
	}
	beginWaiting = func() {}
	for i, handle := range live[:2] {
		k.put(t, handle, []byte{byte(i)}, 0)
		if r, _ := k.c.Commit(handle); r.Outcome.String() != "committed" {
			t.Fatal(r)
		}
	}
	for i := range 2 {
		if got := <-answers[i]; got != "started" {
			t.Fatalf("waiter %d answered %s", i, got)
		}
	}
	select {
	case got := <-answers[2]:
		t.Fatalf("the third waiter took a place: %s", got)
	default:
	}
	cancel()
	if got := <-answers[2]; got != "exhausted" {
		t.Fatalf("the third waiter answered %s when its time ended", got)
	}
}
