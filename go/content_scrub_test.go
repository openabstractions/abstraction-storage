package storage

import (
	"bytes"
	"context"
	"github.com/openabstractions/abstraction-identity/testisolation/personfolders"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openabstractions/abstraction-identity/fileid"
)

// corrupt rewrites a committed blob in place the way bit rot or a tampering
// program would, and seals it again.
func corrupt(t *testing.T, store *ContentStore, digest string, body []byte) {
	t.Helper()
	path := store.blob(hexOf(digest))
	if err := clearReadOnly(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := markReadOnly(path); err != nil {
		t.Fatal(err)
	}
}

// STO-T9: a blob whose bytes no longer hash to its name moves to quarantine
// with its bytes, once, and the good blobs keep their file, bytes and seal.
func TestContentStoreScrubQuarantinesACorruptBlob(t *testing.T) {
	store, err := NewContentStore("fixture", personfolders.TempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	good := [][]byte{[]byte("good one"), []byte("good two")}
	var goodDigests []string
	var before []os.FileInfo
	for _, body := range good {
		_, digest := deliver(t, store, body)
		goodDigests = append(goodDigests, digest)
		info, err := os.Stat(store.blob(hexOf(digest)))
		if err != nil {
			t.Fatal(err)
		}
		before = append(before, info)
	}
	_, bad := deliver(t, store, []byte("original bytes"))
	rotten := []byte("rotten bytes!!")
	corrupt(t, store, bad, rotten)
	var moved []ScrubQuarantine
	at := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	report, err := store.Scrub(context.Background(), ScrubOptions{Now: func() time.Time { return at }, Quarantined: func(q ScrubQuarantine) { moved = append(moved, q) }})
	if err != nil {
		t.Fatal(err)
	}
	if report.Checked != 3 || report.Quarantined != 1 || report.Skipped != 0 || report.Next != "" {
		t.Fatalf("report %+v", report)
	}
	if len(moved) != 1 || moved[0].Digest != bad || moved[0].Actual == bad || moved[0].Size != int64(len(rotten)) {
		t.Fatalf("quarantined %+v", moved)
	}
	if _, ok := store.Find(bad); ok {
		t.Fatal("the corrupt blob is still served under its digest")
	}
	kept, err := os.ReadFile(filepath.Join(store.Root(), QuarantineFolder, moved[0].Moved))
	if err != nil || !bytes.Equal(kept, rotten) {
		t.Fatalf("quarantined bytes %q %v", kept, err)
	}
	for i, digest := range goodDigests {
		requireSealed(t, store, digest, good[i])
		after, err := os.Stat(store.blob(hexOf(digest)))
		if err != nil || !os.SameFile(before[i], after) || !after.ModTime().Equal(before[i].ModTime()) {
			t.Fatalf("good blob %s changed: %v", digest, err)
		}
	}
	// A second pass finds nothing more to move.
	again, err := store.Scrub(context.Background(), ScrubOptions{Quarantined: func(q ScrubQuarantine) { moved = append(moved, q) }})
	if err != nil || again.Checked != 2 || again.Quarantined != 0 || len(moved) != 1 {
		t.Fatalf("second pass %+v %v moved %d", again, err, len(moved))
	}
}

// A pass stops at its budget after its first blob, and the next pass
// continues after the last blob it finished. The pass that reaches the last
// blob ends the walk.
func TestContentStoreScrubResumesAfterItsBudget(t *testing.T) {
	store, err := NewContentStore("fixture", personfolders.TempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"alpha", "bravo", "charlie"} {
		deliver(t, store, []byte(body))
	}
	seen := 0
	after := ""
	for pass := 0; pass < 3; pass++ {
		report, err := store.Scrub(context.Background(), ScrubOptions{After: after, Budget: 1})
		if err != nil || report.Checked != 1 {
			t.Fatalf("pass %d: %+v %v", pass, report, err)
		}
		seen += report.Checked
		after = report.Next
		if (pass < 2) == (after == "") {
			t.Fatalf("pass %d: next %q", pass, after)
		}
	}
	if seen != 3 {
		t.Fatalf("three passes checked %d blobs", seen)
	}
	// The walk starts over after it reached the last blob.
	report, err := store.Scrub(context.Background(), ScrubOptions{After: after})
	if err != nil || report.Checked != 3 || report.Next != "" {
		t.Fatalf("next walk %+v %v", report, err)
	}
}

// A link under a blob name is never followed: the scrub skips it and leaves
// the link and its target as they were.
func TestContentStoreScrubSkipsLinks(t *testing.T) {
	root := personfolders.TempDir(t)
	store, err := NewContentStore("fixture", root)
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(personfolders.TempDir(t), "elsewhere")
	if err := os.WriteFile(outside, []byte("not the named bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	name := store.blob(hexOf("sha256:" + string(bytes.Repeat([]byte("ab"), 32))))
	if err := os.Symlink(outside, name); err != nil {
		t.Skipf("symbolic links unavailable: %v", err)
	}
	report, err := store.Scrub(context.Background(), ScrubOptions{})
	if err != nil || report.Skipped != 1 || report.Quarantined != 0 {
		t.Fatalf("report %+v %v", report, err)
	}
	if info, err := os.Lstat(name); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("link changed: %v", err)
	}
	if got, err := os.ReadFile(outside); err != nil || string(got) != "not the named bytes" {
		t.Fatalf("target changed: %q %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(root, QuarantineFolder)); !os.IsNotExist(err) {
		t.Fatalf("quarantine made for a link: %v", err)
	}
}

// The rate caps the bytes hashed per second.
func TestContentStoreScrubKeepsItsRate(t *testing.T) {
	store, err := NewContentStore("fixture", personfolders.TempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	deliver(t, store, bytes.Repeat([]byte("x"), 64<<10))
	start := time.Now()
	if _, err := store.Scrub(context.Background(), ScrubOptions{Rate: 256 << 10}); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 200*time.Millisecond {
		t.Fatalf("64 KiB at 256 KiB/s took %v", elapsed)
	}
}

func moveFixture(t *testing.T) (fileid.Handle, fileid.Handle, fileid.Handle, string, string) {
	t.Helper()
	root := personfolders.TempDir(t)
	from, to := filepath.Join(root, "from"), filepath.Join(root, "to")
	for _, dir := range []string{from, to} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(from, "a"), []byte("moving"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(to, "b"), []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	fromDir, err := fileid.Open(ctx, fileid.Self, from, fileid.Options{Links: fileid.RefuseLinks})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fromDir.Close() })
	toDir, err := fileid.Open(ctx, fileid.Self, to, fileid.Options{Links: fileid.RefuseLinks})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { toDir.Close() })
	leaf, err := fromDir.Beneath("a", fileid.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { leaf.Close() })
	return fromDir, toDir, leaf, from, to
}

// The quarantine move never replaces a file at its target name.
func TestScrubMoveNeverReplaces(t *testing.T) {
	fromDir, toDir, leaf, from, to := moveFixture(t)
	ctx := context.Background()
	if _, err := moveNoReplace(ctx, fromDir.File(), "a", toDir.File(), "b", leaf.FileID()); err == nil {
		t.Fatal("a move replaced an existing file")
	}
	if got, err := os.ReadFile(filepath.Join(to, "b")); err != nil || string(got) != "kept" {
		t.Fatalf("target %q %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(from, "a")); err != nil || string(got) != "moving" {
		t.Fatalf("source %q %v", got, err)
	}
	if _, err := moveNoReplace(ctx, fromDir.File(), "a", toDir.File(), "c", leaf.FileID()); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(to, "c")); err != nil || string(got) != "moving" {
		t.Fatalf("moved %q %v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(from, "a")); !os.IsNotExist(err) {
		t.Fatalf("source name left: %v", err)
	}
}
