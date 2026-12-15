package modelpack

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"testing"

	"github.com/openabstractions/abstraction-identity/fileid"
)

// A quantised file with a few 16-bit tensors stays plain: its header's
// encodable tensors hold too small a share for a package to pay for its
// write.
func TestPackKeepsAMostlyQuantisedFilePlain(t *testing.T) {
	b := newStoreBed(t, true)
	quant := ggufFile(ggufTensor{"blk.0.ffn.weight", 8, []uint64{32, 16384}, randomBytes(16384*34, 90)},
		ggufTensor{"token_embd.weight", 30, []uint64{32768}, trainedBF16(32768)})
	f, r := b.pack(t, "model-q8.gguf", quant)
	if r.Outcome != IngestPlain {
		t.Fatalf("outcome %+v; log:\n%s", r, b.logs)
	}
	if entries, _ := os.ReadDir(b.folders.Packages); slices.ContainsFunc(entries, func(e os.DirEntry) bool { return !e.IsDir() }) {
		t.Fatalf("a package was written: %v", entries)
	}
	plainKept(t, f, quant)
}

// trainedBF16 is n BF16 weights spread like a trained layer's, which encode
// with a gain.
func trainedBF16(n int) []byte {
	r := rand.New(rand.NewPCG(92, 93))
	out := make([]byte, 2*n)
	for i := range n {
		binary.LittleEndian.PutUint16(out[2*i:], uint16(math.Float32bits(float32(r.NormFloat64()*0.02))>>16))
	}
	return out
}

// proveFill fills digest from its package and proves it as a provider
// host's loader does.
func (b *storeBed) proveFill(t *testing.T, digest string, size int64) {
	t.Helper()
	l := b.loader(t, mainsIdleConditions{})
	rep := mustPackage(t, l, digest)
	s, _, err := l.Fill(context.Background(), rep, digest, size, nil)
	if err != nil {
		t.Fatal(err)
	}
	l.Prove(s, rep, nil)
	s.Close()
	l.Wait()
}

// wholeCopy reports one whole copy of data that a loader reaches after a
// restart: the plain file, or a fill of the package that equals data.
func (b *storeBed) wholeCopy(t *testing.T, f IngestFile, data []byte) bool {
	t.Helper()
	if got, err := os.ReadFile(f.Path); err == nil && bytes.Equal(got, data) {
		return true
	}
	l := b.loader(t, mainsIdleConditions{})
	rep, ok := l.Package(f.Digest)
	if !ok {
		return false
	}
	s, _, err := l.Fill(context.Background(), rep, f.Digest, int64(len(data)), nil)
	if err != nil {
		return false
	}
	defer s.Close()
	return bytes.Equal(sectionBytes(t, s), data)
}

// reopen is the runtime's catalogue after a power cut: the same folder
// opened again.
func (b *storeBed) reopen(t *testing.T) {
	t.Helper()
	policy := DefaultPackPolicy()
	policy.ReplacePlain = true
	c, err := OpenCatalogue(CatalogueOptions{Context: t.Context(), Dir: b.folders.Catalogue, Policy: &policy, PathReaders: noReaders, Logf: b.logs.logf})
	if err != nil {
		t.Fatal(err)
	}
	b.runtime = c
}

// A power cut at each step of replacing a plain file leaves at least one
// whole copy a loader reaches, and the settle pass after the restart ends
// with exactly one: the proven package.
func TestReplacingAPlainFileSurvivesAPowerCutAtEveryStep(t *testing.T) {
	steps := []string{"packed, no proven fill", "fill proven, plain still there", "plain deleted, entry still names it"}
	for _, step := range steps {
		t.Run(step, func(t *testing.T) {
			b := newStoreBed(t, true)
			data := bf16Model()
			f, r := b.pack(t, "model.safetensors", data)
			if r.Outcome != IngestPacked {
				t.Fatalf("outcome %+v", r)
			}
			if step != steps[0] {
				b.proveFill(t, f.Digest, int64(len(data)))
			}
			if step == steps[2] {
				if err := os.Remove(f.Path); err != nil {
					t.Fatal(err)
				}
			}
			b.reopen(t)
			if !b.wholeCopy(t, f, data) {
				t.Fatalf("no whole copy after the cut; log:\n%s", b.logs)
			}
			if _, err := b.runtime.Settle(); err != nil {
				t.Fatal(err)
			}
			if !b.wholeCopy(t, f, data) {
				t.Fatalf("no whole copy after the settle; log:\n%s", b.logs)
			}
			_, plainErr := os.Stat(f.Path)
			if step == steps[0] && plainErr != nil {
				t.Fatalf("the plain file left before a proven fill: %v", plainErr)
			}
			if step != steps[0] {
				e, _ := b.runtime.Lookup(f.Digest)
				if !os.IsNotExist(plainErr) || e.Has(KindPlain) {
					t.Fatalf("plain %v, entry %+v", plainErr, e)
				}
			}
		})
	}
}

// A plain file a load holds open stays through the settle pass; it leaves
// at the pass after the load lets it go.
func TestSettleKeepsAPlainFileALoadHolds(t *testing.T) {
	b := newStoreBed(t, true)
	data := bf16Model()
	f, r := b.pack(t, "model.safetensors", data)
	if r.Outcome != IngestPacked {
		t.Fatalf("outcome %+v", r)
	}
	held, err := os.Open(f.Path)
	if err != nil {
		t.Fatal(err)
	}
	b.proveFill(t, f.Digest, int64(len(data)))
	if _, err := b.runtime.Settle(); err != nil {
		t.Fatal(err)
	}
	plainKept(t, f, data)
	held.Close()
	if removed, err := b.runtime.Settle(); err != nil || !slices.Equal(removed, []string{f.Path}) {
		t.Fatalf("removed %v (%v); log:\n%s", removed, err, b.logs)
	}
}

// A plain file on a drive identity reads as a network drive stays.
func TestSettleKeepsAPlainFileOnANetworkDrive(t *testing.T) {
	b := newStoreBed(t, true)
	data := bf16Model()
	f, r := b.pack(t, "model.safetensors", data)
	if r.Outcome != IngestPacked {
		t.Fatalf("outcome %+v", r)
	}
	b.proveFill(t, f.Digest, int64(len(data)))
	restore := fileid.TreatDriveAsNetwork(f.Path[0])
	removed, err := b.runtime.Settle()
	restore()
	if err != nil || len(removed) != 0 {
		t.Fatalf("removed %v (%v); log:\n%s", removed, err, b.logs)
	}
	plainKept(t, f, data)
}
