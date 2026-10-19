package service

import (
	"context"
	"testing"
	"time"

	storage "github.com/openabstractions/abstraction-storage/go"
)

// expirySoon is a handle lifetime short enough to pass within the test; the
// sweep's timer is armed for it alone.
const expirySoon = 50 * time.Millisecond

// expiryWait bounds the wait when the run sets no deadline: the sweep
// follows the expiry by one timer wake, far inside it under parallel load.
const expiryWait = time.Minute

// expiryPoll is how often the test reads the table while it waits.
const expiryPoll = 10 * time.Millisecond

// A started component sweeps a handle when it expires, then arms no wake while
// nothing is held: an idle component runs no timer.
func TestSweepWakesAtTheSoonestExpiryAndSleepsWhenEmpty(t *testing.T) {
	store, err := storage.NewContentStore("fixture", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c, err := NewComponent(store, permit)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	r := c.registry
	r.mu.Lock()
	r.resources["held"] = &resource{expires: r.now().Add(expirySoon)}
	r.mu.Unlock()
	r.expiry.note(expirySoon)
	deadline, ok := t.Deadline()
	if !ok {
		deadline = time.Now().Add(expiryWait)
	}
	for {
		r.mu.Lock()
		_, held := r.resources["held"]
		r.mu.Unlock()
		c.expiry.mu.Lock()
		armed := !c.expiry.at.IsZero()
		c.expiry.mu.Unlock()
		if !held && !armed {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("held %v, wake armed %v", held, armed)
		}
		time.Sleep(expiryPoll)
	}
}
