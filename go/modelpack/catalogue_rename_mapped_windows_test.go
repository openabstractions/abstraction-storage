package modelpack

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

// mapFileEnv names the file the helper process maps.
const mapFileEnv = "OA_TEST_MAP_FILE"

// TestHelperMapsAFile is the other process of the mapped rename test: it
// maps the file mapFileEnv names, says "mapped", and holds the view until
// its standard input closes.
func TestHelperMapsAFile(t *testing.T) {
	path := os.Getenv(mapFileEnv)
	if path == "" {
		t.Skip("the helper of TestRenameOverAMappedFile")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	m, err := windows.CreateFileMapping(windows.Handle(f.Fd()), nil, windows.PAGE_READONLY, 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(m)
	view, err := windows.MapViewOfFile(m, windows.FILE_MAP_READ, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.UnmapViewOfFile(view)
	os.Stdout.WriteString("mapped\n")
	bufio.NewReader(os.Stdin).ReadString('\n')
}

// A damaged name another process maps is renamed over with a plain C:\
// path: the one-step rename either replaces the name or leaves the mapped
// file under it, never no file, and the mapping's bytes stay as they were.
func TestRenameOverAMappedFile(t *testing.T) {
	dir := t.TempDir()
	if !strings.HasPrefix(strings.ToUpper(dir), `C:\`) {
		t.Skipf("the test folder %s is not on C:", dir)
	}
	name := filepath.Join(dir, "damaged.gguf")
	if err := os.WriteFile(name, []byte("damaged bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(dir, "fresh.gguf")
	if err := os.WriteFile(fresh, []byte("proven bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	beside := name + ".oa-replacing"
	if err := os.Link(fresh, beside); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestHelperMapsAFile$")
	cmd.Env = append(os.Environ(), mapFileEnv+"="+name)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stdin.Close()
		cmd.Wait()
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "mapped" {
		t.Fatalf("the helper did not map the file: %q %v", line, err)
	}
	fellBack := error(nil)
	renameFellBack = func(err error) { fellBack = err }
	t.Cleanup(func() { renameFellBack = func(error) {} })
	err = renameOver(beside, name)
	how := "FileRenameInfoEx"
	if fellBack != nil {
		how = "os.Rename after FileRenameInfoEx refused: " + fellBack.Error()
	}
	t.Logf("renameOver of a mapped name with a plain C:\\ path through %s: %v", how, err)
	got, rerr := os.ReadFile(name)
	switch {
	case rerr != nil:
		t.Fatalf("the name lost its file: %v", rerr)
	case err == nil && !bytes.Equal(got, []byte("proven bytes")):
		t.Fatalf("a rename that succeeded left %q under the name", got)
	case err != nil && !bytes.Equal(got, []byte("damaged bytes")):
		t.Fatalf("a rename that failed left %q under the name", got)
	}
}
