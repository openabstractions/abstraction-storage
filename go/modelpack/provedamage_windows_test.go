package modelpack

import (
	"context"
	"slices"
	"testing"
)

// A fill whose decoded bytes differ from the object (damage after
// admission, in memory or the decoder) is told ProofDamaged by its proof,
// and the catalogue marks the package damaged with no proven fill.
func TestAProofOfADamagedFillTellsDamaged(t *testing.T) {
	b := newStoreBed(t, false)
	data := bf16Model()
	f, r := b.pack(t, "model.safetensors", data)
	if r.Outcome != IngestPacked {
		t.Fatalf("outcome %+v; log:\n%s", r, b.logs)
	}
	l := b.loader(t, mainsIdleConditions{})
	rep, ok := l.Package(f.Digest)
	if !ok {
		t.Fatalf("no package; log:\n%s", b.logs)
	}
	afterDecode = func(view []byte) { view[len(view)/2] ^= 0xff }
	t.Cleanup(func() { afterDecode = nil })
	var rel releases
	s, _, err := l.Fill(context.Background(), rep, f.Digest, int64(len(data)), rel.release)
	afterDecode = nil
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	told := make(chan ProofOutcome, 4)
	l.ProveTold(s, rep, func(o ProofOutcome, _ error) { told <- o })
	if o := <-told; o != ProofDamaged {
		t.Fatalf("the proof told %d, want ProofDamaged", o)
	}
	l.Wait()
	e, _ := b.runtime.Lookup(f.Digest)
	i := slices.IndexFunc(e.Representations, func(x Representation) bool { return x.Kind == KindArchive })
	if i < 0 || !e.Representations[i].Damaged || e.Representations[i].FillProven {
		t.Fatalf("entry %+v; want the package marked damaged with no proven fill", e)
	}
}
