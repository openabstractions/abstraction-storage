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
	"github.com/openabstractions/abstraction-identity/listen"
	storage "github.com/openabstractions/abstraction-storage/go"
	client "github.com/openabstractions/abstraction-storage/go/client"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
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
	allow := func(ctx context.Context, p *identity.Peer, _ string) error {
		if p == nil {
			return errors.New("denied")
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
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.Serve(ctx) }()
	defer func() {
		cancel()
		h.Close()
		<-done
	}()
	reader, writer := client.New(endpoint), client.NewWriter(endpoint)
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
	stored, err := writer.WriteFile(ctx, request(), path)
	if err != nil || stored.Digest != digest || stored.Size != int64(len(body)) {
		t.Fatal(stored, err)
	}
	var got bytes.Buffer
	n, err := reader.ReadVerified(ctx, digest, &got)
	if err != nil || n != int64(len(body)) || !bytes.Equal(got.Bytes(), body) {
		t.Fatalf("read %d bytes: %v", n, err)
	}

	small := []byte("written from memory")
	stored, err = writer.WriteBytes(ctx, request(), small)
	if err != nil || stored.Size != int64(len(small)) {
		t.Fatal(stored, err)
	}
	got.Reset()
	if _, err := reader.ReadVerified(ctx, stored.Digest, &got); err != nil || got.String() != string(small) {
		t.Fatal(got.String(), err)
	}

	var outcome *client.OutcomeError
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
