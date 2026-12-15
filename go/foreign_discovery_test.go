package storage

import (
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// The storage library lists no other program's folders: its stores are the
// ones a caller names, and no function looks for them in the home folder.
func TestStorageLooksInNoOtherProgramsFolders(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		if obj := file.Scope.Lookup("Discover"); obj != nil {
			t.Errorf("%s declares Discover", name)
		}
	}
}
