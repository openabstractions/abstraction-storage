package modelpack

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// vouchedBed admits the package at path, vouched for by its bytes digest,
// as an archive representation of object, and opens a loader over it.
func vouchedBed(t *testing.T, path, object string) (*storeBed, *Loader, Representation) {
	t.Helper()
	b := newStoreBed(t, false)
	archive := fileDigest(t, path)
	if a, err := Admit(context.Background(), b.adm, b.recs, path, AdmitOptions{Object: object, Archive: archive}); err != nil || a.How != AdmittedVouched {
		t.Fatalf("admission %+v, %v", a, err)
	}
	if err := b.runtime.RecordAdmitted(b.adm, b.recs, archive, object); err != nil {
		t.Fatal(err)
	}
	l := b.loader(t, mainsIdleConditions{})
	rep, ok := l.Package(object)
	if !ok || l.ProvenHere(rep, object) {
		t.Fatalf("package %+v (%v); want a vouched package never proven here; log:\n%s", rep, ok, b.logs)
	}
	return b, l, rep
}

// fillTold fills object from rep and answers its proof's first outcome.
func fillTold(t *testing.T, l *Loader, rep Representation, object string, length int64) ProofOutcome {
	t.Helper()
	var rel releases
	s, _, err := l.Fill(context.Background(), rep, object, length, rel.release)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	told := make(chan ProofOutcome, 4)
	l.ProveTold(s, rep, func(o ProofOutcome, _ error) { told <- o })
	o := <-told
	l.Wait()
	return o
}

func archiveOf(t *testing.T, b *storeBed, object string) Representation {
	t.Helper()
	e, _ := b.runtime.Lookup(object)
	i := slices.IndexFunc(e.Representations, func(x Representation) bool { return x.Kind == KindArchive })
	if i < 0 {
		t.Fatalf("entry %+v holds no package", e)
	}
	return e.Representations[i]
}

// A vouched package's first fill is checked on the bytes it placed, with
// no proof from disk: every span and the object's digest match, the proof
// tells ProofProven, the span record is written and the catalogue marks
// the fill proven.
func TestFirstMeetingFillChecksItsOwnBytes(t *testing.T) {
	fx := newFixture(t, nil)
	b, l, rep := vouchedBed(t, fx.pack, fx.digest)
	if o := fillTold(t, l, rep, fx.digest, int64(len(fx.src))); o != ProofProven {
		t.Fatalf("the check told %d, want ProofProven; log:\n%s", o, b.logs)
	}
	if rec, ok := b.recs.Lookup(fx.digest); !ok || !slices.Equal(rec.Spans, fx.index.Spans) {
		t.Fatal("the check wrote no span record of the object")
	}
	if r := archiveOf(t, b, fx.digest); !r.FillProven || r.Damaged {
		t.Fatalf("package %+v; want a proven fill", r)
	}
	if logs := b.logs.String(); strings.Contains(logs, "from disk") {
		t.Fatalf("a first meeting that matched read the package from disk again:\n%s", logs)
	}
}

// A first fill whose bytes differ from the package's index is weighed
// against the package decoded whole from disk before anything is marked. A
// package that decodes to other bytes is damaged. A package that decodes
// to the object leaves the copy in memory as the damage: the package stays
// good, and its fill stays unproven, so the next loan reads u again.
func TestFirstMeetingSpanMismatch(t *testing.T) {
	t.Run("the package holds other bytes", func(t *testing.T) {
		fx := newFixture(t, nil)
		path := forged(t, fx)
		b, l, rep := vouchedBed(t, path, fx.digest)
		if o := fillTold(t, l, rep, fx.digest, int64(len(fx.src))); o != ProofDamaged {
			t.Fatalf("the check told %d, want ProofDamaged; log:\n%s", o, b.logs)
		}
		if r := archiveOf(t, b, fx.digest); !r.Damaged || r.FillProven {
			t.Fatalf("package %+v; want it marked damaged", r)
		}
	})
	t.Run("the copy in memory differs", func(t *testing.T) {
		fx := newFixture(t, nil)
		b, l, rep := vouchedBed(t, fx.pack, fx.digest)
		afterDecode = func(view []byte) { view[len(view)/2] ^= 0xff }
		t.Cleanup(func() { afterDecode = nil })
		var rel releases
		s, _, err := l.Fill(context.Background(), rep, fx.digest, int64(len(fx.src)), rel.release)
		afterDecode = nil
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		told := make(chan ProofOutcome, 4)
		l.ProveTold(s, rep, func(o ProofOutcome, _ error) { told <- o })
		if o := <-told; o != ProofCopyDamaged {
			t.Fatalf("the check told %d, want ProofCopyDamaged; log:\n%s", o, b.logs)
		}
		l.Wait()
		r := archiveOf(t, b, fx.digest)
		if r.Damaged || r.FillProven {
			t.Fatalf("package %+v; want it good with its fill unproven", r)
		}
		next, ok := l.Package(fx.digest)
		if !ok {
			t.Fatal("the loader passes over a good package after a damaged copy in memory")
		}
		if l.ProvenHere(next, fx.digest) {
			t.Fatal("a package whose fill placed other bytes is proven here; its next fill would skip the check")
		}
	})
}

// A first-meeting proof under a loader whose context has ended stops: the
// fill stays unproven and the package is neither damaged nor marked.
func TestFirstMeetingUnderAnEndedContextLeavesTheFillUnproven(t *testing.T) {
	fx := newFixture(t, nil)
	b, _, rep := vouchedBed(t, fx.pack, fx.digest)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	l, err := OpenLoader(b.root, LoaderOptions{Context: ctx, Name: "test", Conditions: mainsIdleConditions{}, Workers: 2, Logf: b.logs.logf})
	if err != nil {
		t.Fatal(err)
	}
	if o := fillTold(t, l, rep, fx.digest, int64(len(fx.src))); o == ProofProven || o == ProofDamaged {
		t.Fatalf("the check told %d under an ended context; log:\n%s", o, b.logs)
	}
	if r := archiveOf(t, b, fx.digest); r.FillProven || r.Damaged {
		t.Fatalf("package %+v; want an unproven, undamaged fill", r)
	}
}
