package modelpack

import (
	"context"
	"testing"
)

// A package OA packed on this computer was proven here when it was packed;
// a vouched package, never decoded here, was not.
func TestAPackPackedHereIsProvenHere(t *testing.T) {
	b := newStoreBed(t, false)
	data := bf16Model()
	f, r := b.pack(t, "model.safetensors", data)
	if r.Outcome != IngestPacked {
		t.Fatalf("outcome %+v; log:\n%s", r, b.logs)
	}
	l := b.loader(t, mainsIdleConditions{})
	rep, ok := l.Package(f.Digest)
	if !ok || rep.FillProven {
		t.Fatalf("package %+v (%v); want one with no proven fill yet", rep, ok)
	}
	if !l.ProvenHere(rep, f.Digest) {
		t.Fatal("a package packed here is not proven here")
	}
	fx := newFixture(t, nil)
	archive := fileDigest(t, fx.pack)
	if _, err := Admit(context.Background(), b.adm, b.recs, fx.pack, AdmitOptions{Object: fx.digest, Archive: archive}); err != nil {
		t.Fatal(err)
	}
	if l.ProvenHere(Representation{Kind: KindArchive, Digest: archive}, fx.digest) {
		t.Fatal("a vouched package is proven here")
	}
}
