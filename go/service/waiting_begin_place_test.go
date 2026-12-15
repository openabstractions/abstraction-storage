package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	casapi "github.com/openabstractions/abstraction-cas/go/api"
	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
	storage "github.com/openabstractions/abstraction-storage/go"
	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
	client "github.com/openabstractions/abstraction-storage/go/client"
)

// Through the storage service's own dispatch, with two places: an app's
// uploads fill the writer, three more Begins wait in its line, and a reader
// call still answers at once. Waiting Begins hold no place.
func TestWaitingBeginsHoldNoPlaceInTheService(t *testing.T) {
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
	endpoint := listen.Endpoint(fmt.Sprintf("storage-begin-place-%d", os.Getpid()))
	h, err := Listen(endpoint, store, allow)
	if err != nil {
		t.Fatal(err)
	}
	h.slots = listen.NewCallAdmission(2)
	if err := h.EnableWriter(allow, 1<<20, casapi.BoundedFileStore{MaxBytes: MaxRecordFileBytes}, filepath.Join(dir, "records.json")); err != nil {
		t.Fatal(err)
	}
	deadline, _ := t.Deadline()
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- h.Serve(ctx) }()
	defer func() {
		cancel()
		h.Close()
		<-served
	}()
	writer := client.NewWriter(endpoint)
	digest := func(i int) string {
		sum := sha256.Sum256([]byte{byte(i)})
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	begin := func(c context.Context, i int) (api.BeginResult, error) {
		return writer.Begin(c, fmt.Sprintf("begin-place-%09d", i), digest(i), 1)
	}
	for i := range MaxUploadsPerScope {
		if r, err := begin(ctx, i); err != nil || r.Outcome != api.BeginOutcomeStarted {
			t.Fatal(i, r, err)
		}
	}
	inLine := make(chan struct{}, 3)
	old := beginWaiting
	beginWaiting = func() { inLine <- struct{}{} }
	defer func() { beginWaiting = old }()
	waits, leave := context.WithCancel(ctx)
	defer leave()
	ended := make(chan struct{}, 3)
	for i := range 3 {
		go func() {
			//unchecked: these Begins end when the test leaves
			begin(waits, MaxUploadsPerScope+i)
			ended <- struct{}{}
		}()
		select {
		case <-inLine:
		case <-ctx.Done():
			t.Fatal("a Begin did not wait in the line")
		}
	}
	reader := client.NewWithTransport(listen.FrameClient{Endpoint: endpoint})
	answered := make(chan error, 1)
	go func() {
		_, err := api.NewContentReaderClient(reader.Transport().WithContext(ctx)).Open(digest(0))
		answered <- err
	}()
	select {
	case err := <-answered:
		if err != nil {
			t.Fatal(err)
		}
	case <-ended:
		t.Fatal("a waiting Begin ended before the reader answered")
	case <-ctx.Done():
		t.Fatal("the reader call waited behind the waiting Begins")
	}
}
