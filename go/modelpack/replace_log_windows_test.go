package modelpack

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// The log line of a removed plain file names the file, its size and the
// proven package that replaces it, so the person can trace where the bytes
// went.
func TestSettleLogsTheRemovedFileItsSizeAndPackage(t *testing.T) {
	b := newStoreBed(t, true)
	data := bf16Model()
	f, r := b.pack(t, "model.safetensors", data)
	if r.Outcome != IngestPacked {
		t.Fatalf("outcome %+v", r)
	}
	b.proveFill(t, f.Digest, int64(len(data)))
	if removed, err := b.runtime.Settle(); err != nil || !slices.Equal(removed, []string{f.Path}) {
		t.Fatalf("removed %v (%v); log:\n%s", removed, err, b.logs)
	}
	line := ""
	for _, l := range strings.Split(b.logs.String(), "\n") {
		if strings.Contains(l, "was removed") {
			line = l
		}
	}
	for _, want := range []string{f.Path, fmt.Sprintf("%d bytes", len(data)), r.Package} {
		if !strings.Contains(line, want) {
			t.Errorf("the removal line %q does not name %q", line, want)
		}
	}
}
