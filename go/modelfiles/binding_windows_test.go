//go:build windows

package modelfiles

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/openabstractions/abstraction-identity/fileid"
)

// A file's binding holds while nobody writes it and changes when its bytes
// change, even when its size and last-write time are put back; on a volume
// with a change journal it carries the file's USN and reads journaled, and
// on one without it reads unjournaled.
func TestAFileBindingChangesWhenTheFileIsWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "weights.bin")
	if err := os.WriteFile(path, []byte("the first bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	binding := func() string {
		t.Helper()
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		b, err := FileBinding(f.Fd())
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	first := binding()
	if again := binding(); again != first {
		t.Fatalf("an unchanged file read %q, then %q", first, again)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("other bytes here"[:len("the first bytes")]), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	after := binding()
	t.Logf("binding %s, after the write %s", first, after)
	if journaled := strings.Contains(first, ":usn:"); BindingJournaled(first) != journaled {
		t.Fatalf("binding %s reads journaled %v", first, !journaled)
	}
	if !BindingJournaled(first) {
		// A volume that keeps a journal must give the file its USN; one
		// without, as exFAT, binds by size and time alone.
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		var data [80]byte
		var n uint32
		if windows.DeviceIoControl(windows.Handle(f.Fd()), fsctlQueryUSNJournal, nil, 0, &data[0], uint32(len(data)), &n, nil) == nil {
			_, err := fileid.FileUSN(windows.Handle(f.Fd()))
			t.Fatalf("the volume keeps a change journal, but the binding %s holds no USN: %v", first, err)
		}
		t.Skip("the test folder's volume keeps no change journal; size and time alone bind the file")
	}
	if after == first {
		t.Fatal("a file written with its size and time put back read its old binding")
	}
}
