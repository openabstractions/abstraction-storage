//go:build oa_identitytest

package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/identitytest"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
)

// boxScopeCase holds four callers of one account and one image: the image run
// outside every box, two workspaces of one boxed app and a box of another app.
type boxScopeCase struct {
	image                        string
	plain, boxA, boxA2, otherApp nativeWriterCase
}

func boxScopeCases(t *testing.T) boxScopeCase {
	t.Helper()
	image := filepath.Join(t.TempDir(), "node.exe")
	if err := os.WriteFile(image, []byte("inert fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	user := func(box string) identity.User {
		u := identity.User{Kind: "windows", SID: "owner"}
		if box != "" {
			u.Container = identity.Container{Kind: "appcontainer", ID: "S-1-15-2-1-2-3-4-5-6-7", Box: box}
		}
		return u
	}
	peers := identitytest.New(t,
		identitytest.Facts{User: user(""), Path: image},
		identitytest.Facts{User: user("opencode/0123456789abcdef"), Path: image},
		identitytest.Facts{User: user("opencode/fedcba9876543210"), Path: image},
		identitytest.Facts{User: user("comfyui/0123456789abcdef"), Path: image})
	var out []nativeWriterCase
	for _, peer := range peers {
		binding := receivingNativeBinding(peer, "owner")
		if binding == nil {
			t.Fatal("proven fixture has no binding")
		}
		out = append(out, nativeWriterCase{peer, binding})
	}
	return boxScopeCase{image, out[0], out[1], out[2], out[3]}
}

func TestBoxedCallerOwnsItsBoxAndNeverTheImage(t *testing.T) {
	c := boxScopeCases(t)
	// The image run outside every box keeps its exact pre-box bytes.
	raw, _ := json.Marshal([]string{"owner-program@1", "windows", "owner", filepath.Clean(c.image)})
	if c.plain.binding.legacy != string(raw) || callerScope(c.plain.peer, "owner") != string(raw) {
		t.Fatalf("unboxed legacy scope changed: %s", c.plain.binding.legacy)
	}
	if o := c.plain.binding.owner; o.Executable != filepath.Clean(c.image) || o.Program != identity.CanonicalProgramPath(filepath.Clean(c.image)) {
		t.Fatalf("unboxed owner changed: %+v", o)
	}
	for subject, n := range map[string]nativeWriterCase{
		"box:opencode/0123456789abcdef": c.boxA, "box:opencode/fedcba9876543210": c.boxA2, "box:comfyui/0123456789abcdef": c.otherApp,
	} {
		o := n.binding.owner
		if o.Program != subject || o.Executable != subject || !o.valid(o.scope()) {
			t.Fatalf("%s owner %+v", subject, o)
		}
		if strings.Contains(n.binding.legacy, "node.exe") || strings.Contains(o.scope(), "node.exe") {
			t.Fatalf("%s scope names the image: %s", subject, n.binding.legacy)
		}
	}
	all := []nativeWriterCase{c.plain, c.boxA, c.boxA2, c.otherApp}
	for i, a := range all {
		for j, b := range all {
			if i == j {
				continue
			}
			if a.binding.owner.scope() == b.binding.owner.scope() || a.binding.legacy == b.binding.legacy ||
				a.binding.owner.scope() == b.binding.legacy || a.binding.owner.sameProgram(b.binding.owner) {
				t.Fatalf("callers %d and %d share a scope", i, j)
			}
			ctx := context.WithValue(context.Background(), nativeBindingKey{}, a.binding)
			if ownsScope(ctx, a.binding.owner.scope(), b.binding.legacy) || ownsScope(ctx, a.binding.owner.scope(), b.binding.owner.scope()) {
				t.Fatalf("caller %d owns caller %d's records", i, j)
			}
		}
	}
}

// A box owner pairs only with its own subject as observation; an image path
// observation under a box program, and a box observation under an image
// program, are refused.
func TestBoxOwnerValidationKeepsProgramAndObservationTogether(t *testing.T) {
	c := boxScopeCases(t)
	mixed := c.boxA.binding.owner
	mixed.Executable = filepath.Clean(c.image)
	if mixed.valid(mixed.scope()) {
		t.Fatal("box program with image observation admitted")
	}
	mixed = c.plain.binding.owner
	mixed.Executable = "box:opencode/0123456789abcdef"
	if mixed.valid(mixed.scope()) {
		t.Fatal("image program with box observation admitted")
	}
	app := c.boxA.binding.owner
	app.Program, app.Executable = "box:opencode", "box:opencode"
	if app.valid(app.scope()) {
		t.Fatal("app-level rule subject admitted as an owner")
	}
}

func TestBoxedWriterRecordsStaySeparateAndSurviveRestart(t *testing.T) {
	c := boxScopeCases(t)
	k := newWriterCase(t, 1<<20)
	request := strings.Repeat("b", 32)
	write := func(n nativeWriterCase, scope string, body []byte) {
		t.Helper()
		k.c = n.receiver(k.c)
		if scope != "" {
			// A row written before native bindings existed.
			k.c.scope, k.c.ctx = scope, context.Background()
		}
		begun, _ := k.c.Begin(request, named(body), int64(len(body)))
		if begun.Outcome != api.BeginOutcomeStarted {
			t.Fatal(begun)
		}
		k.put(t, begun.Upload.Handle, body, 0)
		if done, _ := k.c.Commit(begun.Upload.Handle); done.Outcome != api.CommitOutcomeCommitted {
			t.Fatal(done)
		}
	}
	// The unboxed image holds the request under its legacy scope; the boxes
	// reuse the request id with other bytes, and a shared row would conflict.
	write(c.plain, c.plain.binding.legacy, []byte("legacy image bytes"))
	write(c.boxA, "", []byte("box a bytes"))
	write(c.boxA2, "", []byte("box a2 bytes"))
	write(c.otherApp, "", []byte("other app bytes"))
	k.restart(t, time.Now)
	for n, body := range map[*nativeWriterCase]string{&c.boxA: "box a bytes", &c.boxA2: "box a2 bytes", &c.otherApp: "other app bytes"} {
		k.c = n.receiver(k.c)
		replay, _ := k.c.Begin(request, named([]byte(body)), int64(len(body)))
		if replay.Outcome != api.BeginOutcomeCommitted {
			t.Fatalf("%s replay after restart: %+v", n.binding.owner.Program, replay)
		}
		rec := k.w.records[n.binding.owner.scope()+"\x00"+request]
		if rec == nil || rec.native == nil || rec.native.Program != n.binding.owner.Program || rec.native.Executable != n.binding.owner.Program {
			t.Fatalf("%s record lost its box owner: %+v", n.binding.owner.Program, rec)
		}
	}
	// The unboxed image reaches its own legacy row and none of the boxes'.
	k.c = c.plain.receiver(k.c)
	body := []byte("legacy image bytes")
	if replay, _ := k.c.Begin(request, named(body), int64(len(body))); replay.Outcome != api.BeginOutcomeCommitted {
		t.Fatalf("unboxed legacy replay: %+v", replay)
	}
	if len(k.w.records) != 4 {
		t.Fatalf("records %d", len(k.w.records))
	}
}
