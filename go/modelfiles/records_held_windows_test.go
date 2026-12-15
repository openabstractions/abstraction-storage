package modelfiles

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A record file another program holds without delete sharing makes Put
// wait until its caller ends. Meanwhile another record of the same store
// reads, the held record stays as it was, and the end answers the caller's
// error with the held file's name and leaves no partly written record.
func TestASpanRecordWriteToAHeldFileEndsWithItsCaller(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spans")
	records, err := OpenSpanRecords(dir)
	if err != nil {
		t.Fatal(err)
	}
	record := func(text string) SpanRecord {
		sum := sha256.Sum256([]byte(text))
		return SpanRecord{Digest: "sha256:" + hex.EncodeToString(sum[:]), Length: int64(len(text)), Spans: []string{hex.EncodeToString(sum[:])}}
	}
	held, other := record("weights another program holds"), record("weights read meanwhile")
	held.Bindings = []string{"posix:1:1:3"}
	for _, rec := range []SpanRecord{held, other} {
		if err := records.Put(t.Context(), rec); err != nil {
			t.Fatal(err)
		}
	}
	heldPath, err := records.path(held.Digest)
	if err != nil {
		t.Fatal(err)
	}
	// os.Open shares reads and writes, never delete: a replace of the
	// file is refused while it stays open, as a scanner's open is.
	holder, err := os.Open(heldPath)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	changed := held
	changed.Bindings = []string{"posix:1:2:3"}
	done := make(chan error, 1)
	go func() { done <- records.Put(ctx, changed) }()

	// The Put waits while its partly written record exists beside the
	// held file.
	for {
		select {
		case err := <-done:
			t.Fatalf("Put returned before its caller ended: %v", err)
		default:
		}
		if temps, _ := filepath.Glob(filepath.Join(dir, tempPrefix+"*")); len(temps) > 0 {
			break
		}
		if t.Context().Err() != nil {
			t.Fatal("Put never started its write")
		}
	}
	select {
	case err := <-done:
		t.Fatalf("Put returned before its caller ended: %v", err)
	default:
	}
	if got, ok := records.Lookup(other.Digest); !ok || got.Digest != other.Digest {
		t.Fatal("another record did not read while a Put waited")
	}
	if got, ok := records.Lookup(held.Digest); !ok || !slices.Equal(got.Bindings, held.Bindings) {
		t.Fatalf("the held record reads %v, %v while a Put waited; want it as it was", got, ok)
	}

	cancel()
	err = <-done
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Put answered %v; want the caller's end", err)
	}
	if !strings.Contains(err.Error(), heldPath) {
		t.Fatalf("Put answered %v; want the held file %s named", err, heldPath)
	}
	if temps, _ := filepath.Glob(filepath.Join(dir, tempPrefix+"*")); len(temps) != 0 {
		t.Fatalf("partly written records stayed: %v", temps)
	}
	holder.Close()
	if got, ok := records.Lookup(held.Digest); !ok || !slices.Equal(got.Bindings, held.Bindings) {
		t.Fatalf("the held record reads %v, %v after the refused Put; want it as it was", got, ok)
	}
}
