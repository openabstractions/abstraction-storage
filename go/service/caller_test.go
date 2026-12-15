package service

import (
	"bytes"
	"os/user"
	"strings"
	"testing"

	identity "github.com/openabstractions/abstraction-identity"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
)

const pairedProgram = "remote:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func pairedCaller(owner string) Caller {
	return Caller{Subject: identity.Subject{AccountKind: "windows", Account: owner, Program: pairedProgram}}
}

// pairedWriter is the writer ServicesFor serves a paired key.
func pairedWriter(t *testing.T, g *guardCase) writeReceiver {
	t.Helper()
	for _, s := range g.component.ServicesFor(t.Context(), pairedCaller(g.component.owner)) {
		if d, ok := s.(*api.ContentWriterDispatcher); ok {
			return d.Handler.(writeReceiver)
		}
	}
	t.Fatal("no writer served to a paired key")
	return writeReceiver{}
}

// A paired key writes through the one writer: its upload counts against its
// own app budget, and the disk floor refuses it as it refuses a local app.
func TestPairedKeyWritesThroughTheOneWriter(t *testing.T) {
	g := newGuardCase(t)
	key := pairedWriter(t, g)
	if key.scope == "" {
		t.Fatal("the paired key has no scope")
	}
	first := bytes.Repeat([]byte("p"), 60)
	g.commit(t, key, "request-paired-0000001", first)
	if _, ok := g.store.Find(named(first)); !ok {
		t.Fatal("the paired commit did not land in the store")
	}
	g.budget, g.budgetOn = 100, true
	second := bytes.Repeat([]byte("q"), 50)
	if out, _ := key.Begin("request-paired-0000002", named(second), int64(len(second))); out.Outcome != api.BeginOutcomeExhausted {
		t.Fatalf("a paired write beyond its budget: %+v", out)
	}
	local := g.receiver(t, `C:\apps\one.exe`)
	g.commit(t, local, "request-local-00000001", second)
	g.budgetOn = false
	g.free, g.floor = 1000, 600
	big := bytes.Repeat([]byte("b"), 500)
	if out, _ := key.Begin("request-paired-0000003", named(big), int64(len(big))); out.Outcome != api.BeginOutcomeExhausted {
		t.Fatalf("a paired write below the floor: %+v", out)
	}
}

func TestPairedScopeNeverEqualsALocalScope(t *testing.T) {
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	owner := current.Uid
	binding := pairedBinding(pairedCaller(owner).Subject, owner)
	if binding == nil {
		t.Fatal("a valid paired subject has no binding")
	}
	for _, program := range []string{`C:\apps\one.exe`, "/usr/bin/one", "box:app/work"} {
		local := nativeOwner{AccountKind: "windows", Account: owner, Program: program, Executable: program}
		if local.scope() == binding.owner.scope() || legacyOwnerProgramJSON("windows", owner, program) == binding.owner.scope() {
			t.Fatalf("local %s shares the paired scope", program)
		}
	}
	// A local observation can never carry a remote program.
	spoof := nativeOwner{AccountKind: "windows", Account: owner, Program: pairedProgram, Executable: `C:\apps\one.exe`}
	if spoof.valid(spoof.scope()) {
		t.Fatal("a local image passed as a paired subject")
	}
	if pairedBinding(identity.Subject{AccountKind: "windows", Account: "someone-else", Program: pairedProgram}, owner) != nil {
		t.Fatal("a paired subject of another account was bound")
	}
	if pairedBinding(identity.Subject{AccountKind: "windows", Account: owner, Program: `C:\apps\one.exe`}, owner) != nil {
		t.Fatal("a local program was bound without a Peer")
	}
	if !strings.HasPrefix(binding.owner.scope(), nativeScopeProfile+":") {
		t.Fatalf("paired scope %q", binding.owner.scope())
	}
}

func TestNoPeerServesReaderAndWriterOnly(t *testing.T) {
	g := newGuardCase(t)
	services := g.component.ServicesFor(t.Context(), pairedCaller(g.component.owner))
	if len(services) != 2 {
		t.Fatalf("served %d services", len(services))
	}
	if _, ok := services[0].(*api.ContentReaderDispatcher); !ok {
		t.Fatalf("first service %T", services[0])
	}
	if _, ok := services[1].(*api.ContentWriterDispatcher); !ok {
		t.Fatalf("second service %T", services[1])
	}
	// A caller with no Peer and no valid subject has no scope.
	for _, s := range g.component.ServicesFor(t.Context(), Caller{}) {
		if d, ok := s.(*api.ContentWriterDispatcher); ok && d.Handler.(writeReceiver).scope != "" {
			t.Fatal("an unnamed caller got a scope")
		}
	}
}
