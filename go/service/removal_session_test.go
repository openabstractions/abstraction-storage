package service

import (
	"testing"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
)

// A session names one process for its life: a process OA cannot name has
// none, and a later process on the same pid has another.
func TestRemovalSessionNamesOneProcess(t *testing.T) {
	start := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	if got := peerSession(nil); got != "" {
		t.Fatalf("no peer: %q", got)
	}
	if got := peerSession(&identity.Peer{}); got != "" {
		t.Fatalf("unknown process: %q", got)
	}
	for _, p := range []identity.Process{{PID: 7, StartTime: start, Recycled: true}, {PID: 7}, {StartTime: start}} {
		if got := processSession(p); got != "" {
			t.Fatalf("%+v: %q, want none", p, got)
		}
	}
	first := processSession(identity.Process{PID: 7, StartTime: start})
	later := processSession(identity.Process{PID: 7, StartTime: start.Add(time.Second)})
	if first == "" || first == later {
		t.Fatalf("pid reuse: %q and %q", first, later)
	}
}
