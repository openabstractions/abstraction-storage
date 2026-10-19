package service

import (
	"sync"
	"time"
)

// expiry wakes a component's sweep when the soonest entry of its tables
// (handles, uploads, request records and listing snapshots) expires, and
// leaves it asleep while no entry is held. Each table reports, after its
// sweep, the wait until its own soonest expiry on its own clock; the wake
// itself is armed on the monotonic clock.
type expiry struct {
	mu   sync.Mutex
	at   time.Time // the armed wake; zero while none is armed or a sweep runs
	kick chan struct{}
}

func newExpiry() *expiry { return &expiry{kick: make(chan struct{}, 1)} }

// note reports an entry that expires after the given wait. It wakes the
// sweep when that comes before the armed wake. A nil expiry ignores it.
func (e *expiry) note(after time.Duration) {
	if e == nil {
		return
	}
	at := time.Now().Add(after)
	e.mu.Lock()
	wake := e.at.IsZero() || at.Before(e.at)
	if wake {
		e.at = at
	}
	e.mu.Unlock()
	if wake {
		select {
		case e.kick <- struct{}{}:
		default:
		}
	}
}

// begin opens a sweep: an entry noted while it runs wakes the next one.
func (e *expiry) begin() {
	e.mu.Lock()
	e.at = time.Time{}
	e.mu.Unlock()
}

// arm records the next wake after a sweep and returns the channel that
// delivers it, or nil with no entry held. It stops the previous timer.
func (e *expiry) arm(previous *time.Timer, soonest soonest) (*time.Timer, <-chan time.Time) {
	if previous != nil {
		previous.Stop()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !soonest.ok {
		return nil, nil
	}
	e.at = time.Now().Add(soonest.wait)
	timer := time.NewTimer(soonest.wait)
	return timer, timer.C
}

// soonest is the shortest wait until an entry a sweep kept expires.
type soonest struct {
	wait time.Duration
	ok   bool
}

func (s *soonest) add(wait time.Duration) {
	if !s.ok || wait < s.wait {
		s.wait, s.ok = wait, true
	}
}

func (s *soonest) join(other soonest) {
	if other.ok {
		s.add(other.wait)
	}
}
