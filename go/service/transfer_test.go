package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	casapi "github.com/openabstractions/abstraction-cas/go/api"
	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/go/testwait"
	"github.com/openabstractions/abstraction-identity/listen"
	storage "github.com/openabstractions/abstraction-storage/go"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
	client "github.com/openabstractions/abstraction-storage/go/client"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

// The Go helpers write a file and bytes under their own digests and read them
// back verified through the framed reader and writer services.
func TestVerifiedTransferHelpers(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("current Program proof limitation")
	}
	dir := t.TempDir()
	if runtime.GOOS != "windows" {
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	store, err := storage.NewContentStore("fixture", filepath.Join(dir, "content"))
	if err != nil {
		t.Fatal(err)
	}
	var deniedStage atomic.Int32
	allow := func(ctx context.Context, p *identity.Peer, _ string) error {
		if p == nil {
			return errors.New("denied")
		}
		if call, ok := WriteCallFrom(ctx); ok && int32(call.Stage) == deniedStage.Load() {
			return errors.New("denied stage")
		}
		return ctx.Err()
	}
	endpoint := listen.Endpoint(fmt.Sprintf("storage-transfer-%d", os.Getpid()))
	h, err := Listen(endpoint, store, allow)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.EnableWriter(allow, 1<<20, casapi.BoundedFileStore{MaxBytes: MaxRecordFileBytes}, filepath.Join(dir, "records.json")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := testwait.ContextFrom(t, context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.Serve(ctx) }()
	defer func() {
		cancel()
		h.Close()
		<-done
	}()
	reader, writer := client.NewWithTransport(listen.FrameClient{Endpoint: endpoint}), client.NewWriter(endpoint)
	request := func() string {
		id, err := client.NewRequestID()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	body := bytes.Repeat([]byte("verified transfer "), 20000) // several appends
	path := filepath.Join(dir, "body")
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	fileRequest := request()
	begun, err := writer.Begin(ctx, fileRequest, digest, int64(len(body)))
	if err != nil || begun.Outcome != api.BeginOutcomeStarted || begun.Upload == nil {
		t.Fatal(begun, err)
	}
	first := body[:client.MaxAppendBytes]
	appended, err := writer.Append(ctx, *begun.Upload, 0, first)
	if err != nil || appended.Outcome != api.AppendOutcomeAccepted || appended.Received != int64(len(first)) {
		t.Fatal(appended, err)
	}
	stored, err := writer.Write(ctx, fileRequest, digest, bytes.NewReader(body), int64(len(body)))
	if err != nil || stored.Digest != digest || stored.Size != int64(len(body)) {
		t.Fatal(stored, err)
	}
	var got bytes.Buffer
	n, err := reader.ReadVerified(ctx, digest, &got)
	if err != nil || n != int64(len(body)) || !bytes.Equal(got.Bytes(), body) {
		t.Fatalf("read %d bytes: %v", n, err)
	}

	small := []byte("written from memory")
	smallSum := sha256.Sum256(small)
	stored, err = writer.Write(ctx, request(), "sha256:"+hex.EncodeToString(smallSum[:]), bytes.NewReader(small), int64(len(small)))
	if err != nil || stored.Digest != "sha256:"+hex.EncodeToString(smallSum[:]) || stored.Size != int64(len(small)) {
		t.Fatal(stored, err)
	}
	got.Reset()
	if _, err := reader.ReadVerified(ctx, stored.Digest, &got); err != nil || got.String() != string(small) {
		t.Fatal(got.String(), err)
	}

	var outcome *client.OutcomeError
	deniedStage.Store(int32(WriteBegin))
	if _, err := writer.Write(ctx, request(), digest, bytes.NewReader(body), int64(len(body))); !errors.As(err, &outcome) || outcome.Operation != "begin" || outcome.Outcome != "forbidden" {
		t.Fatalf("denied Begin on an existing digest: %v", err)
	}
	for _, denied := range []struct {
		stage     WriteStage
		operation string
	}{
		{WriteAppend, "append"},
		{WriteCommit, "commit"},
		{WritePublish, "commit"},
	} {
		contents := []byte(fmt.Sprintf("denied write at stage %d", denied.stage))
		if err := os.WriteFile(path, contents, 0600); err != nil {
			t.Fatal(err)
		}
		deniedStage.Store(int32(denied.stage))
		if _, err := writer.Write(ctx, request(), named(contents), bytes.NewReader(contents), int64(len(contents))); !errors.As(err, &outcome) || outcome.Operation != denied.operation || outcome.Outcome != "forbidden" {
			t.Fatalf("denied stage %d: %v", denied.stage, err)
		}
		if _, ok := store.Find(named(contents)); ok {
			t.Fatalf("denied stage %d published a blob", denied.stage)
		}
	}
	deniedStage.Store(0)

	if _, err := reader.ReadVerified(ctx, "sha256:"+strings.Repeat("0", 64), &got); !errors.As(err, &outcome) || outcome.Outcome != "not_found" {
		t.Fatalf("missing digest: %v", err)
	}

	// Bytes changed at rest are never returned as verified.
	ref, ok := store.Find(digest)
	if !ok {
		t.Fatal("written object not found")
	}
	corrupt := bytes.Clone(body)
	corrupt[0] ^= 1
	blob := store.Path(ref)
	if err := os.Chmod(blob, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blob, corrupt, 0600); err != nil {
		t.Fatal(err)
	}
	got.Reset()
	_, err = reader.ReadVerified(ctx, digest, &got)
	if !errors.Is(err, client.ErrDigestMismatch) && !errors.As(err, &outcome) {
		t.Fatalf("corrupt object read as verified: %v", err)
	}
}
