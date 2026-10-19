package storage

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openabstractions/abstraction-identity/fileid"
)

func junction(t *testing.T, link, target string) {
	t.Helper()
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = os.Remove(link) })
}

// A junction under a blob name is skipped and its target is left alone.
func TestContentStoreScrubSkipsAJunction(t *testing.T) {
	store, err := NewContentStore("fixture", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	if err := os.WriteFile(filepath.Join(target, "inside"), []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	junction(t, store.blob(strings.Repeat("ab", 32)), target)
	report, err := store.Scrub(context.Background(), ScrubOptions{})
	if err != nil || report.Skipped != 1 || report.Quarantined != 0 {
		t.Fatalf("report %+v %v", report, err)
	}
	if got, err := os.ReadFile(filepath.Join(target, "inside")); err != nil || string(got) != "kept" {
		t.Fatalf("junction target changed: %q %v", got, err)
	}
}

// A quarantine folder that is a junction is refused: the corrupt blob stays
// in the store, unserved bytes go nowhere else, and the junction's target
// receives nothing.
func TestContentStoreScrubRefusesAJunctionedQuarantine(t *testing.T) {
	store, err := NewContentStore("fixture", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, bad := deliver(t, store, []byte("original"))
	corrupt(t, store, bad, []byte("rotten!!"))
	elsewhere := t.TempDir()
	junction(t, filepath.Join(store.Root(), QuarantineFolder), elsewhere)
	report, err := store.Scrub(context.Background(), ScrubOptions{})
	if err == nil || report.Quarantined != 0 {
		t.Fatalf("report %+v %v", report, err)
	}
	if _, ok := store.Find(bad); !ok {
		t.Fatal("the blob left the store through a junction")
	}
	if entries, err := os.ReadDir(elsewhere); err != nil || len(entries) != 0 {
		t.Fatalf("junction target received %v %v", entries, err)
	}
}

// On Windows the move goes through a handle on the expected file: a name that
// holds another file is refused and nothing moves.
func TestScrubMoveRefusesAnotherFile(t *testing.T) {
	fromDir, toDir, _, from, to := moveFixture(t)
	other, err := toDir.Beneath("b", fileid.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := moveNoReplace(context.Background(), fromDir.File(), "a", toDir.File(), "c", other.FileID()); !errors.Is(err, ErrRemovalChanged) {
		t.Fatalf("move of an unexpected file: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(to, "c")); !os.IsNotExist(err) {
		t.Fatalf("something moved: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(from, "a")); err != nil {
		t.Fatal(err)
	}
}
