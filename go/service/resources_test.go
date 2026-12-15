package service

import (
	"context"
	"errors"
	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/go/testwait"
	storage "github.com/openabstractions/abstraction-storage/go"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func fixture(t *testing.T) (*registry, receiver, string, string) {
	t.Helper()
	dir := t.TempDir()
	digest := "sha256:" + strings.Repeat("a", 64)
	path := filepath.Join(dir, strings.Repeat("a", 64))
	if e := os.WriteFile(path, []byte("unverified fixture bytes"), 0600); e != nil {
		t.Fatal(e)
	}
	r := newRegistry(storage.NewForeignStore("fixture", dir, ""), func(context.Context, *identity.Peer, string) error { return nil })
	t.Cleanup(r.close)
	return r, receiver{r, "account-program", nil, context.Background()}, digest, path
}

func TestResourceDetectsSameSizeRewriteWithRestoredTime(t *testing.T) {
	r, c, digest, path := fixture(t)
	opened, err := c.Open(digest)
	if err != nil || opened.Outcome.String() != "opened" {
		t.Fatal(opened, err)
	}
	h := opened.Resource.Handle
	v := r.resources[h]
	before := v.stamp
	deadline := testwait.Deadline(t)
	for {
		if err := os.WriteFile(path, []byte(strings.Repeat("x", int(v.initial.Size()))), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, v.initial.ModTime(), v.initial.ModTime()); err != nil {
			t.Fatal(err)
		}
		after, info, err := identity.FileStamp(v.file)
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() != v.initial.Size() || !info.ModTime().Equal(v.initial.ModTime()) {
			t.Fatal("fixture changed size/time")
		}
		if after != before {
			break
		}
		if time.Now().After(deadline) {
			t.Skip("filesystem does not expose an advanced change stamp")
		}
	}
	got, err := c.Read(h, 0, 3)
	if err != nil || got.Outcome.String() != "changed" || got.Chunk != nil {
		t.Fatal(got, err)
	}
	if next, _ := c.Read(h, 0, 3); next.Outcome.String() != "gap" {
		t.Fatal(next)
	}
}
func TestResourceScopeExpiryRevocationAndMutation(t *testing.T) {
	r, c, d, path := fixture(t)
	opened, e := c.Open(d)
	if e != nil || opened.Outcome.String() != "opened" || opened.Resource.Verification.String() != "unverified" {
		t.Fatal(opened, e)
	}
	h := opened.Resource.Handle
	foreign := c
	foreign.scope = "another-program"
	x, _ := foreign.Read(h, 0, 3)
	if x.Outcome.String() != "forbidden" {
		t.Fatal(x)
	}
	first, _ := c.Read(h, 0, 3)
	if string(first.Chunk.Data) != "unv" || first.Chunk.EOF {
		t.Fatal(first)
	}
	if e := os.WriteFile(path, []byte("changed and longer fixture bytes"), 0600); e != nil {
		t.Fatal(e)
	}
	changed, _ := c.Read(h, 3, 3)
	if changed.Outcome.String() != "changed" || changed.Chunk != nil {
		t.Fatal(changed)
	}
	gap, _ := c.Read(h, 0, 3)
	if gap.Outcome.String() != "gap" {
		t.Fatal(gap)
	}
	opened, _ = c.Open(d)
	r.policy = func(context.Context, *identity.Peer, string) error { return errors.New("revoked") }
	denied, _ := c.Read(opened.Resource.Handle, 0, 3)
	if denied.Outcome.String() != "forbidden" {
		t.Fatal(denied)
	}
	closed, _ := c.Close(opened.Resource.Handle)
	if closed.Outcome.String() != "closed" {
		t.Fatal(closed)
	}
	r.policy = func(context.Context, *identity.Peer, string) error { return nil }
	opened, _ = c.Open(d)
	r.now = func() time.Time { return time.Now().Add(IdleLifetime + time.Second) }
	expired, _ := c.Read(opened.Resource.Handle, 0, 3)
	if expired.Outcome.String() != "gap" {
		t.Fatal(expired)
	}
}

type counted struct {
	storage.Store
	finds atomic.Int32
}

func (c *counted) Find(d string) (storage.Ref, bool) { c.finds.Add(1); return c.Store.Find(d) }
func TestPolicyBeforeLookupAndMissingLocal(t *testing.T) {
	r, c, d, _ := fixture(t)
	store := &counted{Store: r.store}
	r.store = store
	r.policy = func(context.Context, *identity.Peer, string) error { return errors.New("denied") }
	x, _ := c.Open(d)
	if x.Outcome.String() != "forbidden" || store.finds.Load() != 0 {
		t.Fatal(x, store.finds.Load())
	}
	r.policy = func(context.Context, *identity.Peer, string) error { return nil }
	x, _ = c.Open(d)
	if x.Outcome.String() != "unsupported" || store.finds.Load() != 0 {
		t.Fatal(x)
	}
	if h, e := Listen("unused", store, nil); e == nil || h != nil {
		t.Fatal("missing policy accepted")
	}
}
func TestResourceLimitsShutdownAndNoCallbackGlobalLock(t *testing.T) {
	r, c, d, _ := fixture(t)
	for i := 0; i < MaxPerScope; i++ {
		x, _ := c.Open(d)
		if x.Outcome.String() != "opened" {
			t.Fatal(x)
		}
	}
	x, _ := c.Open(d)
	if x.Outcome.String() != "exhausted" {
		t.Fatal(x)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	r.policy = func(context.Context, *identity.Peer, string) error { close(entered); <-release; return nil }
	done := make(chan struct{})
	go func() { c.Open(d); close(done) }()
	<-entered
	closed := make(chan struct{})
	go func() { r.close(); close(closed) }()
	select {
	case <-closed:
	case <-testwait.After(t):
		t.Fatal("policy held global lock")
	}
	close(release)
	<-done
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.resources) != 0 || len(r.pending) != 0 {
		t.Fatal("resources survived close")
	}
}
func TestReadBoundsAndExactEOF(t *testing.T) {
	_, c, d, _ := fixture(t)
	opened, _ := c.Open(d)
	resource := opened.Resource
	x, _ := c.Read(resource.Handle, resource.Size, 1)
	if x.Outcome.String() != "data" || !x.Chunk.EOF || len(x.Chunk.Data) != 0 {
		t.Fatal(x)
	}
	for _, n := range []int64{-1, 0, 65537} {
		x, _ = c.Read(resource.Handle, 0, n)
		if x.Outcome.String() != "invalid" || x.Chunk != nil {
			t.Fatal(x)
		}
	}
}
