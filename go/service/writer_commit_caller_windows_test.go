package service

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	casapi "github.com/openabstractions/abstraction-cas/go/api"
	identity "github.com/openabstractions/abstraction-identity"
	storage "github.com/openabstractions/abstraction-storage/go"
)

// An archive Commit whose caller leaves after the staged file is synced still
// commits, and the caller's retry finds the stored content.
func TestCommitFinishesAfterItsCallerLeaves(t *testing.T) {
	root := t.TempDir()
	store, err := storage.NewContentStore("runtime-content", root)
	if err != nil {
		t.Fatal(err)
	}
	w, err := newWriters(store, permit, 1, casapi.BoundedFileStore{MaxBytes: MaxRecordFileBytes}, filepath.Join(t.TempDir(), "writer-records.json"), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.close)
	program := filepath.Join(root, "installed-panel.exe")
	native := nativeOwner{AccountKind: "windows", Account: "owner", Program: identity.NormalizeSubjectProgram(program), Executable: program}
	actor := ArchiveActor(native)
	body := []byte("archive body")
	digest := named(body)
	id := "00112233445566778899aabbccddeeff"
	check := func(context.Context, WriteCall) error { return nil }
	caller, leave := context.WithCancel(t.Context())
	capture := archiveStagedKey
	t.Cleanup(func() { archiveStagedKey = capture })
	archiveStagedKey = func(ctx context.Context, f *os.File) (string, error) {
		leave()
		return capture(ctx, f)
	}
	//unchecked: the caller left; its own answer may be the cut
	w.placeArchive(caller, actor, id, digest, int64(len(body)), bytes.NewReader(body), check)
	archiveStagedKey = capture
	if _, found := store.Find(digest); !found {
		t.Fatal("a Commit whose caller left after the sync was dropped")
	}
	if err := w.placeArchive(t.Context(), actor, id, digest, int64(len(body)), nil, check); err != nil {
		t.Fatalf("the retry did not find the stored content: %v", err)
	}
}
