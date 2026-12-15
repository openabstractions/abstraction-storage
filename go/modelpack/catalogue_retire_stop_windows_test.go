package modelpack

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var errStopped = errors.New("stopped, as a crash does")

// stopAt makes RetireDamaged stop after its n-th change on disk; it
// answers whether that change was reached.
func stopAt(t *testing.T, n int) *bool {
	t.Helper()
	reached := new(bool)
	steps := 0
	old := retireStep
	retireStep = func() error {
		steps++
		if steps == n {
			*reached = true
			return errStopped
		}
		return nil
	}
	t.Cleanup(func() { retireStep = old })
	return reached
}

// A clean-up stopped after any one change on disk is finished by the next
// pass: every name leads to the proven bytes, no damaged entry stays to
// refuse a good file, and the bytes a program wrote into the damaged file
// stay beside it.
func TestRetireDamagedStoppedAfterEachStepIsFinishedByTheNextPass(t *testing.T) {
	for _, written := range []bool{false, true} {
		for n := 1; ; n++ {
			b := newRetireBed(t)
			name, fresh := b.modelName(t)
			other := filepath.Join(b.dir, "model", "part-3.gguf")
			if err := os.Link(b.damaged, other); err != nil {
				t.Fatal(err)
			}
			if _, err := b.c.RecordName(other); err != nil {
				t.Fatal(err)
			}
			var wrote []byte
			if written {
				wrote = b.writeInto(t)
				if err := os.Remove(b.damaged); err != nil {
					t.Fatal(err)
				}
			}
			reached := stopAt(t, n)
			_, err := b.c.RetireDamaged(b.object, b.records)
			if !*reached {
				if err != nil {
					t.Fatalf("written %v: a pass with no stop: %v", written, err)
				}
				break
			}
			if !errors.Is(err, errStopped) {
				t.Fatalf("written %v, step %d: %v", written, n, err)
			}
			retireStep = func() error { return nil }
			// Before a load proves the copy again, a pass returns without
			// an error and loses no name; while the damage stays recorded,
			// it changes nothing on disk.
			before := folderState(t, b.dir)
			if _, err := b.c.RetireDamaged(b.object, b.records); err != nil {
				t.Fatalf("written %v, step %d: the unproven pass: %v", written, n, err)
			}
			for _, p := range []string{name, other, fresh} {
				if _, err := os.Stat(p); err != nil {
					t.Fatalf("written %v, step %d: the unproven pass lost %s: %v", written, n, p, err)
				}
			}
			if b.c.Damaged(b.object) {
				if after := folderState(t, b.dir); after != before {
					t.Fatalf("written %v, step %d: the unproven pass changed the folder:\n%s\n%s", written, n, before, after)
				}
			}
			// A new name of the copy changes its binding when the guard
			// closes; the next load proves the copy again, as here.
			b.proveHere(t, fresh)
			if _, err := b.c.RetireDamaged(b.object, b.records); err != nil {
				t.Fatalf("written %v, step %d: the next pass: %v", written, n, err)
			}
			e, _ := b.c.Lookup(b.object)
			for _, r := range e.Representations {
				if r.Damaged {
					t.Fatalf("written %v, step %d: a damaged entry stayed: %+v", written, n, e)
				}
			}
			for _, p := range []string{name, other, fresh} {
				if got, err := os.ReadFile(p); err != nil || !bytes.Equal(got, b.text) {
					t.Fatalf("written %v, step %d: %s reads %q (%v)", written, n, p, got, err)
				}
				if b.c.PlainDamaged(b.object, p) {
					t.Fatalf("written %v, step %d: %s is refused", written, n, p)
				}
			}
			if written {
				found := false
				for _, p := range []string{name + ".damaged", other + ".damaged"} {
					if got, err := os.ReadFile(p); err == nil && bytes.Equal(got[:len(wrote)], wrote) {
						found = true
					}
				}
				if !found {
					t.Fatalf("step %d: the written bytes were lost", n)
				}
			} else if _, err := os.Lstat(b.damaged); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("step %d: the damaged file stayed: %v", n, err)
			}
		}
	}
}

// A proven copy that cannot be held against writes changes nothing: the
// damaged file and its names stay until a pass can hold the copy.
func TestRetireDamagedChangesNothingWhileTheCopyCannotBeHeld(t *testing.T) {
	b := newRetireBed(t)
	name, fresh := b.modelName(t)
	w, err := os.OpenFile(fresh, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	removed, err := b.c.RetireDamaged(b.object, b.records)
	w.Close()
	if err != nil || len(removed) != 0 {
		t.Fatalf("removed %v (%v)", removed, err)
	}
	if !sameFile(name, b.damaged) {
		t.Fatal("the model's name was replaced while the copy was open for writing")
	}
}

// folderState lists every file under dir beside the model files with its
// size and contents' digest, the catalogue and span folders left out.
func folderState(t *testing.T, dir string) string {
	t.Helper()
	var out strings.Builder
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if base := d.Name(); base == "catalogue" || base == "spans" {
				return filepath.SkipDir
			}
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		fmt.Fprintf(&out, "%s %d %x\n", p, len(b), sum[:8])
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out.String()
}
