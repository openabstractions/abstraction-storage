package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	identity "github.com/openabstractions/abstraction-identity"
	storage "github.com/openabstractions/abstraction-storage/go"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
)

func missingFixture(t *testing.T, policy Policy) (receiver, []string) {
	t.Helper()
	store, err := storage.NewContentStore("fixture", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var digests []string
	for _, body := range []string{"present", "absent"} {
		digests = append(digests, fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(body))))
	}
	ref, err := store.Place(digests[0], 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.Path(ref), []byte("present"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Commit(ref); err != nil {
		t.Fatal(err)
	}
	return receiver{registry: newRegistry(store, policy), scope: "fixture-scope", ctx: context.Background()}, digests
}

// STO-R14: every decision comes before any lookup and a refused digest reads
// as missing; a failed decision answers unavailable; an unproven caller, a
// caller that may read none, a non-canonical digest and an empty or oversized
// batch answer without a lookup. No call holds a handle.
func TestMissingDecidesBeforeLookup(t *testing.T) {
	var decided []string
	var sawMissingCall bool
	permitAll := func(ctx context.Context, _ *identity.Peer, digest string) error {
		decided = append(decided, digest)
		sawMissingCall = MissingCallFrom(ctx)
		return nil
	}
	r, digests := missingFixture(t, permitAll)
	got, _ := r.Missing([]string{digests[0], digests[1], digests[0]})
	if got.Outcome != api.MissingOutcomeAnswered || !reflect.DeepEqual(got.Missing, []string{digests[1]}) || len(decided) != 2 || !sawMissingCall {
		t.Fatalf("permitted: %+v decided %v marked %v", got, decided, sawMissingCall)
	}
	if len(r.registry.resources) != 0 || len(r.registry.pending) != 0 {
		t.Fatal("Missing took a handle slot")
	}

	refuseAbsent := func(_ context.Context, _ *identity.Peer, digest string) error {
		if digest == digests[0] {
			return errors.New("refused")
		}
		return nil
	}
	r.registry.policy = refuseAbsent
	if got, _ := r.Missing([]string{digests[0], digests[1]}); got.Outcome != api.MissingOutcomeAnswered || !reflect.DeepEqual(got.Missing, digests) {
		t.Fatalf("a present digest the caller may not read must read as missing: %+v", got)
	}
	if got, _ := r.Missing([]string{digests[0]}); got.Outcome != api.MissingOutcomeForbidden || len(got.Missing) != 0 {
		t.Fatalf("no readable digest: %+v", got)
	}

	r.registry.policy = func(_ context.Context, _ *identity.Peer, digest string) error {
		if digest == digests[1] {
			return fmt.Errorf("lookup: %w", ErrPolicyUnavailable)
		}
		return nil
	}
	if got, _ := r.Missing(digests); got.Outcome != api.MissingOutcomeUnavailable || len(got.Missing) != 0 {
		t.Fatalf("failed decision: %+v", got)
	}

	r.registry.policy = permitAll
	unproven := r
	unproven.scope = ""
	if got, _ := unproven.Missing(digests); got.Outcome != api.MissingOutcomeForbidden {
		t.Fatalf("unproven caller: %+v", got)
	}
	tooMany := make([]string, MaxMissingDigests+1)
	for i := range tooMany {
		tooMany[i] = digests[0]
	}
	for _, asked := range [][]string{nil, tooMany, {"sha256:" + strings.Repeat("A", 64)}, {digests[0], "md5:00"}} {
		if got, _ := r.Missing(asked); got.Outcome != api.MissingOutcomeInvalid {
			t.Fatalf("invalid batch %d: %+v", len(asked), got)
		}
	}
}
