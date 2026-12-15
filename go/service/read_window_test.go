package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"github.com/openabstractions/abstraction-identity/go/budget"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
	storage "github.com/openabstractions/abstraction-storage/go"
	client "github.com/openabstractions/abstraction-storage/go/client"
)

// windowSlots is a read share of share calls that never runs short: only the
// share limits the reader.
type windowSlots struct {
	mu    sync.Mutex
	share int
	held  int
}

func (s *windowSlots) Take(context.Context) error { s.mu.Lock(); s.held++; s.mu.Unlock(); return nil }
func (s *windowSlots) TryTake() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held >= s.share {
		return false
	}
	s.held++
	return true
}
func (s *windowSlots) Give() { s.mu.Lock(); s.held--; s.mu.Unlock() }
func (s *windowSlots) Free() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.held < s.share
}
func (s *windowSlots) Share() int { s.mu.Lock(); defer s.mu.Unlock(); return s.share }

func (s *windowSlots) setShare(n int) { s.mu.Lock(); s.share = n; s.mu.Unlock() }

// lateHead is how long every eighth chunk's read waits, so that it is the
// head of the window while the reads behind it finish; the others answer at
// once.
const lateHead = 20 * time.Millisecond

// slowUse is how long the reader takes to use one chunk: slower than a read,
// so finished reads wait behind it as they do behind a busy model host.
const slowUse = 2 * time.Millisecond

// countingWriter records how many chunks were used, each after slowUse.
type countingWriter struct {
	written atomic.Int64
	used    func(n int64)
}

func (w *countingWriter) Write(p []byte) (int, error) {
	time.Sleep(slowUse)
	n := w.written.Add(1)
	if w.used != nil {
		w.used(n)
	}
	return len(p), nil
}

// readThroughWindow reads 96 chunks with every eighth one late behind a slow
// consumer, a share of first, and from the 40th chunk used on a share of
// then; it answers the most chunks started and not used after that point.
func readThroughWindow(t *testing.T, first, then int) int64 {
	t.Helper()
	if runtime.GOOS == "darwin" {
		t.Skip("current Program proof limitation")
	}
	dir := t.TempDir()
	store, err := storage.NewContentStore("fixture", filepath.Join(dir, "content"))
	if err != nil {
		t.Fatal(err)
	}
	body := bytes.Repeat([]byte("w"), 96*client.MaxAppendBytes)
	sum := sha256.Sum256(body)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	ref, err := store.Place(digest, int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.Path(ref), body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Commit(ref); err != nil {
		t.Fatal(err)
	}
	allow := func(ctx context.Context, p *identity.Peer, _ string) error { return ctx.Err() }
	endpoint := listen.Endpoint(fmt.Sprintf("storage-window-%d-%d", os.Getpid(), first))
	h, err := Listen(endpoint, store, allow)
	if err != nil {
		t.Fatal(err)
	}
	slots := &windowSlots{share: first}
	const shrinkAt = 40
	out := &countingWriter{used: func(n int64) {
		if n == shrinkAt {
			slots.setShare(then)
		}
	}}
	var started, most atomic.Int64
	h.registry.readStarting = func(offset int64) {
		n := started.Add(1)
		if used := out.written.Load(); used > shrinkAt+int64(first) {
			if open := n - used; open > most.Load() {
				most.Store(open)
			}
		}
		if offset/client.MaxAppendBytes%8 == 0 {
			time.Sleep(lateHead)
		}
	}
	ctx := t.Context()
	done := make(chan error, 1)
	serving, stop := context.WithCancel(ctx)
	go func() { done <- h.Serve(serving) }()
	t.Cleanup(func() { stop(); h.Close(); <-done })
	reader := client.NewWithTransport(listen.FrameClient{Endpoint: endpoint})
	n, err := reader.ReadVerified(budget.WithCalls(ctx, slots), digest, out)
	if err != nil || n != int64(len(body)) {
		t.Fatalf("read %d of %d bytes: %v", n, len(body), err)
	}
	return most.Load()
}

// One read may start after the window's last use and before the next, so
// the share plus that one is the most a reader holds.
func TestReadAheadStaysInsideTheShare(t *testing.T) {
	if got := readThroughWindow(t, 4, 4); got > 4+1 {
		t.Fatalf("%d chunks were started and not written with a share of 4", got)
	}
}

// A share that drops while the read runs, as other turns join, narrows the
// window it had grown to.
func TestReadAheadFollowsAShrinkingShare(t *testing.T) {
	if got := readThroughWindow(t, 12, 4); got > 4+1 {
		t.Fatalf("%d chunks were started and not written after the share fell from 12 to 4", got)
	}
}
