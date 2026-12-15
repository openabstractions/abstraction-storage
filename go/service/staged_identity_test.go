package service

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	casapi "github.com/openabstractions/abstraction-cas/go/api"
	identity "github.com/openabstractions/abstraction-identity"
	storage "github.com/openabstractions/abstraction-storage/go"
)

type memoryStaging struct{ bytes.Buffer }

func (*memoryStaging) Publish(context.Context, []byte) (bool, error) { return false, nil }
func (*memoryStaging) Discard() error                                { return nil }

// Sealed uploads belong to their program: two programs upload the same
// text at once without busy, and no identity of an unfinished sealed upload
// reaches the saved records.
func TestStagedUploadsArePerProgramAndUnsaved(t *testing.T) {
	content, err := storage.NewContentStore("fixture", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	policy := func(ctx context.Context, _ *identity.Peer, _ string) error {
		if call, _ := WriteCallFrom(ctx); call.Stage == WriteBegin {
			return ErrRequireBytes
		}
		return nil
	}
	records := filepath.Join(t.TempDir(), "records.json")
	w, err := newWriters(content, policy, 1<<20, casapi.BoundedFileStore{MaxBytes: MaxRecordFileBytes}, records, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.close)
	w.staging = func(context.Context, *identity.Peer, string, int64) Staging { return &memoryStaging{} }
	text := []byte("chat text both programs send")
	digest := named(text)
	for _, scope := range []string{"account-first", "account-second"} {
		c := writeReceiver{writers: w, scope: scope, ctx: context.Background()}
		if begun, _ := c.Begin(strings.Repeat("r", 20)+scope[8:], digest, int64(len(text))); begun.Outcome.String() != "started" {
			t.Fatalf("%s: Begin answered %v", scope, begun.Outcome)
		}
	}
	saved, err := os.ReadFile(records)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if bytes.Contains(saved, []byte(digest)) {
		t.Fatal("an unfinished sealed upload's digest is in the saved records")
	}
}
