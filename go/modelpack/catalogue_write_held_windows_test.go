//go:build windows

package modelpack

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// A catalogue write holds the folder lock, and an engine start waits behind
// it. A write whose entry another program holds without delete sharing ends
// after a few tries, with an error and a log line, while the catalogue's
// context keeps running.
func TestACatalogueWriteGivesUpOnAHeldEntry(t *testing.T) {
	b := newIngestBed(t)
	c := b.catalogueOf(t, true, noReaders)
	model := filepath.Join(t.TempDir(), "model.safetensors")
	for _, p := range []string{model, model + ".second"} {
		if err := os.WriteFile(p, []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	object := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := c.RecordPathRead(model, object, 4); err != nil {
		t.Fatalf("first record: %v", err)
	}
	entry, err := c.path(object)
	if err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(entry)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	done := make(chan error, 1)
	go func() { done <- c.RecordPathRead(model+".second", object, 4) }()
	// The write gives up at once; half the test's own time leaves the other
	// half to report a write that kept retrying. A run without a deadline
	// waits for the test context.
	var limit <-chan time.Time
	if deadline, ok := t.Deadline(); ok {
		timer := time.NewTimer(time.Until(deadline) / 2)
		defer timer.Stop()
		limit = timer.C
	}
	select {
	case <-t.Context().Done():
		t.Fatal("the test ended while a write over a held entry still ran")
	case err := <-done:
		if err == nil {
			t.Fatal("a write over a held entry reported success")
		}
	case <-limit:
		windows.CloseHandle(h)
		<-done
		t.Fatal("a write over a held entry kept retrying while it held the folder lock")
	}
	if got := b.logs.String(); !strings.Contains(got, "was not written") {
		t.Fatalf("no log line for the write given up:\n%s", got)
	}
}
