package layout

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// devTrustExempt names programs that link identity without layout. peerid
// is a demo that does not ship; layout's module depends on identity's, and
// its -dev-trust flag names the folder. Conformance fixtures stand in for
// other parties.
var devTrustExempt = []string{
	"github.com/openabstractions/abstraction-identity/cmd/peerid",
	"github.com/openabstractions/abstractions/conformance/",
}

// Every OA program that links identity also links layout, whose load
// registers the machine's development trust list folder. A program
// without it reads development-signed images as unsigned.
func TestEveryProgramLinkingIdentityLinksLayout(t *testing.T) {
	gowork, err := exec.CommandContext(t.Context(), "go", "env", "GOWORK").Output()
	if err != nil || strings.TrimSpace(string(gowork)) == "" || strings.TrimSpace(string(gowork)) == "off" {
		t.Skipf("no Go workspace: %v", err)
	}
	root := filepath.Dir(strings.TrimSpace(string(gowork)))
	if _, err := os.Stat(filepath.Join(root, "scripts", "split.manifest")); err != nil {
		t.Skip("private monorepo check; a published checkout's workspace holds no sibling programs")
	}
	cmd := exec.CommandContext(t.Context(), "go", "list", "-e", "-f",
		`{{if eq .Name "main"}}{{.ImportPath}}|{{join .Deps " "}}{{end}}`, "all")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	const identity = "github.com/openabstractions/abstraction-identity"
	const layout = "github.com/openabstractions/abstraction-storage/go/layout"
	checked := 0
	for _, line := range strings.Split(string(out), "\n") {
		program, deps, ok := strings.Cut(strings.TrimSpace(line), "|")
		if !ok {
			continue
		}
		set := map[string]bool{}
		for _, d := range strings.Fields(deps) {
			set[d] = true
		}
		if !set[identity] {
			continue
		}
		exempt := false
		for _, prefix := range devTrustExempt {
			exempt = exempt || strings.HasPrefix(program, prefix)
		}
		if exempt {
			continue
		}
		checked++
		if !set[layout] {
			t.Errorf("%s links identity without layout; it reads development-signed images as unsigned", program)
		}
	}
	if checked == 0 {
		t.Fatal("no program linking identity was found")
	}
}
