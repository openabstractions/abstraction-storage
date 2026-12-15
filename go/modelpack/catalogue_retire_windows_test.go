package modelpack

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/openabstractions/abstraction-identity/fileid"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/openabstractions/abstraction-storage/go/modelfiles"
	"golang.org/x/sys/windows"
)

// retireBed is a catalogue with one damaged plain file of object.
type retireBed struct {
	c       *Catalogue
	records *modelfiles.SpanRecords
	dir     string
	object  string
	text    []byte
	damaged string
}

func newRetireBed(t *testing.T) *retireBed {
	t.Helper()
	dir := t.TempDir()
	c, err := OpenCatalogue(CatalogueOptions{Context: t.Context(), Dir: filepath.Join(dir, "catalogue"), KeepPlain: true, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	records, err := modelfiles.OpenSpanRecords(filepath.Join(dir, "spans"))
	if err != nil {
		t.Fatal(err)
	}
	text := []byte("model weights to retire")
	sum := sha256.Sum256(text)
	b := &retireBed{c: c, records: records, dir: dir, object: "sha256:" + hex.EncodeToString(sum[:]), text: text, damaged: filepath.Join(dir, "damaged.gguf")}
	b.write(t, b.damaged)
	if err := c.RecordPlain(b.damaged, b.object, int64(len(text))); err != nil {
		t.Fatal(err)
	}
	if err := c.MarkPlainDamaged(b.damaged, b.object, int64(len(text))); err != nil {
		t.Fatal(err)
	}
	return b
}

// proveHere binds the object's span record to the file at path, as a fill
// that hashed it on this computer does.
func (b *retireBed) proveHere(t *testing.T, path string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := modelfiles.FileBinding(f.Fd())
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	n := (int64(len(b.text)) + modelfiles.ChunkSize - 1) / modelfiles.ChunkSize
	spans := make([]string, n)
	for i := range spans {
		sum := sha256.Sum256([]byte{byte(i)})
		spans[i] = hex.EncodeToString(sum[:])
	}
	if err := b.records.Put(t.Context(), modelfiles.SpanRecord{Digest: b.object, Length: int64(len(b.text)), Spans: spans, Bindings: []string{binding}}); err != nil {
		t.Fatal(err)
	}
}

func (b *retireBed) write(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, b.text, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readOnly(t *testing.T, path string) bool {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	a, err := windows.GetFileAttributes(p)
	if err != nil {
		t.Fatal(err)
	}
	return a&windows.FILE_ATTRIBUTE_READONLY != 0
}

// A copy that only stands in the catalogue, with no span record bound to
// it on this computer, retires nothing: the damaged file stays. Once a fill
// proves the copy here, the damaged file goes.
func TestRetireDamagedKeepsTheFileBesideAnUnprovenCopy(t *testing.T) {
	b := newRetireBed(t)
	other := filepath.Join(b.dir, "other.gguf")
	b.write(t, other)
	identity, err := identityOf(other)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.c.record(b.object, int64(len(b.text)), false,
		Representation{Kind: KindPlain, Digest: b.object, Size: int64(len(b.text)), Path: other, Identity: identity}); err != nil {
		t.Fatal(err)
	}
	removed, err := b.c.RetireDamaged(b.object, b.records)
	if err != nil || len(removed) != 0 {
		t.Fatalf("removed %v (%v)", removed, err)
	}
	if _, err := os.Stat(b.damaged); err != nil {
		t.Fatalf("the damaged file left: %v", err)
	}
	b.proveHere(t, other)
	if removed, err := b.c.RetireDamaged(b.object, b.records); err != nil || len(removed) != 1 || removed[0] != b.damaged {
		t.Fatalf("a proven copy retired %v (%v)", removed, err)
	}
}

// A read-only damaged file with two recorded names loses one name at a
// time: the name left keeps the read-only mark and its bytes. A name the
// catalogue does not record keeps the file whole.
func TestRetireDamagedKeepsTheReadOnlyMarkOfTheOtherName(t *testing.T) {
	b := newRetireBed(t)
	second := filepath.Join(b.dir, "work", "second.gguf")
	if err := os.MkdirAll(filepath.Dir(second), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(b.damaged, second); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(b.damaged, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		os.Chmod(b.damaged, 0o600)
		os.Chmod(second, 0o600)
	})
	e, _ := b.c.Lookup(b.object)
	first := e.Representations[0]
	identity, err := identityOf(b.damaged)
	if err != nil {
		t.Fatal(err)
	}
	first.Identity = identity
	if err := removePlain(first, 1); err == nil {
		t.Fatal("a file of two names left under a record of one")
	}
	if err := removePlain(first, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(b.damaged); !os.IsNotExist(err) {
		t.Fatalf("the first name stayed: %v", err)
	}
	if !readOnly(t, second) {
		t.Fatal("the other name lost its read-only mark")
	}
	if got, err := os.ReadFile(second); err != nil || !bytes.Equal(got, b.text) {
		t.Fatalf("the other name's bytes changed: %v", err)
	}
}

// A part of a model of several files keeps its name in the model's folder:
// once a proven copy stands, the damaged file goes and that name leads to
// the proven copy.
func TestRetireDamagedLinksTheModelsNameToTheProvenCopy(t *testing.T) {
	b := newRetireBed(t)
	name := filepath.Join(b.dir, "model", "part-2.gguf")
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(b.damaged, name); err != nil {
		t.Fatal(err)
	}
	if objects, err := b.c.RecordName(name); err != nil || len(objects) != 1 {
		t.Fatalf("name recorded for %v (%v)", objects, err)
	}
	fresh := filepath.Join(b.dir, "fresh.gguf")
	b.write(t, fresh)
	if err := b.c.RecordPlain(fresh, b.object, int64(len(b.text))); err != nil {
		t.Fatal(err)
	}
	b.proveHere(t, fresh)
	removed, err := b.c.RetireDamaged(b.object, b.records)
	if err != nil || len(removed) != 2 {
		t.Fatalf("removed %v (%v)", removed, err)
	}
	if _, err := os.Lstat(b.damaged); !os.IsNotExist(err) {
		t.Fatalf("the damaged result stayed: %v", err)
	}
	if !sameFile(name, fresh) {
		t.Fatalf("the model's name leads elsewhere")
	}
	e, _ := b.c.Lookup(b.object)
	for _, r := range e.Representations {
		if r.Damaged {
			t.Fatalf("a damaged name stayed recorded: %+v", e)
		}
	}
	if got, ok := b.c.Choose(nil, b.object, true); !ok || got.Damaged {
		t.Fatalf("chose %+v (%v)", got, ok)
	}
}

// modelName gives the damaged file a second, recorded name in a model's
// folder and a proven copy beside it, and answers the name and the copy.
func (b *retireBed) modelName(t *testing.T) (string, string) {
	t.Helper()
	name := filepath.Join(b.dir, "model", "part-2.gguf")
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(b.damaged, name); err != nil {
		t.Fatal(err)
	}
	if _, err := b.c.RecordName(name); err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(b.dir, "fresh.gguf")
	b.write(t, fresh)
	if err := b.c.RecordPlain(fresh, b.object, int64(len(b.text))); err != nil {
		t.Fatal(err)
	}
	b.proveHere(t, fresh)
	return name, fresh
}

// A proven copy that can be neither linked nor copied under the model's
// name removes nothing: the name and the damaged file stay, marked, and the next call
// replaces them.
func TestRetireDamagedKeepsTheNameWhenNoLinkIsMade(t *testing.T) {
	b := newRetireBed(t)
	name, fresh := b.modelName(t)
	linkName = func(string, string) error { return os.ErrPermission }
	roomFor = func(string, int64) error { return os.ErrInvalid }
	t.Cleanup(func() { linkName, roomFor = os.Link, freeSpace })
	if removed, err := b.c.RetireDamaged(b.object, b.records); !errors.Is(err, ErrNoRoomForName) || len(removed) != 0 {
		t.Fatalf("removed %v (%v)", removed, err)
	}
	for _, p := range []string{name, b.damaged} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s left: %v", p, err)
		}
	}
	if !b.c.Damaged(b.object) {
		t.Fatal("the damage mark left")
	}
	if got, ok := b.c.Choose(nil, b.object, true); !ok || got.Path != fresh {
		t.Fatalf("chose %+v (%v)", got, ok)
	}
	linkName, roomFor = os.Link, freeSpace
	if removed, err := b.c.RetireDamaged(b.object, b.records); err != nil || len(removed) != 2 {
		t.Fatalf("the next call removed %v (%v)", removed, err)
	}
}

// Stopped between its two steps, the replacement leaves the damaged file
// under the model's name, never no file; the next call finishes it.
func TestRetireDamagedStoppedMidwayLeavesAFileUnderTheName(t *testing.T) {
	b := newRetireBed(t)
	name, fresh := b.modelName(t)
	replaceStep = func() error { return os.ErrDeadlineExceeded }
	t.Cleanup(func() { replaceStep = func() error { return nil } })
	if removed, err := b.c.RetireDamaged(b.object, b.records); err != nil || len(removed) != 0 {
		t.Fatalf("removed %v (%v)", removed, err)
	}
	if !sameFile(name, b.damaged) {
		t.Fatalf("the name lost its file")
	}
	replaceStep = func() error { return nil }
	// The link made before the stop changed the copy's binding while the
	// copy refused writes; that binding is proven too.
	if removed, err := b.c.RetireDamaged(b.object, b.records); err != nil || len(removed) != 2 {
		t.Fatalf("removed %v (%v)", removed, err)
	}
	if !sameFile(name, fresh) {
		t.Fatalf("the name leads elsewhere")
	}
}

// Where no link can be made, a copy of the proven file streamed beside the
// name and proven against its digest takes the name in one step.
func TestRetireDamagedCopiesWhereNoLinkIsMade(t *testing.T) {
	b := newRetireBed(t)
	name, fresh := b.modelName(t)
	linkName = func(string, string) error { return os.ErrPermission }
	t.Cleanup(func() { linkName = os.Link })
	if removed, err := b.c.RetireDamaged(b.object, b.records); err != nil || len(removed) != 2 {
		t.Fatalf("removed %v (%v)", removed, err)
	}
	got, err := os.ReadFile(name)
	if err != nil || !bytes.Equal(got, b.text) {
		t.Fatalf("the name holds %q (%v)", got, err)
	}
	if sameFile(name, fresh) {
		t.Fatal("the name is a link, not a copy")
	}
	if _, err := os.Lstat(name + ".oa-replacing"); !os.IsNotExist(err) {
		t.Fatalf("the copy's own name stayed: %v", err)
	}
	identity, err := identityOf(name)
	if err != nil {
		t.Fatal(err)
	}
	e, _ := b.c.Lookup(b.object)
	if !slices.ContainsFunc(e.Representations, func(r Representation) bool { return r.Path == name && r.Identity == identity && !r.Damaged }) {
		t.Fatalf("the name is not recorded as the copy: %+v", e)
	}
}

// With no link and no room for a copy, nothing is removed, the name keeps
// the damaged file, and the error says there is no room.
func TestRetireDamagedWithoutRoomKeepsTheName(t *testing.T) {
	b := newRetireBed(t)
	name, _ := b.modelName(t)
	linkName = func(string, string) error { return os.ErrPermission }
	roomFor = func(string, int64) error { return os.ErrInvalid }
	t.Cleanup(func() { linkName, roomFor = os.Link, freeSpace })
	removed, err := b.c.RetireDamaged(b.object, b.records)
	if !errors.Is(err, ErrNoRoomForName) || len(removed) != 0 {
		t.Fatalf("removed %v (%v)", removed, err)
	}
	if !sameFile(name, b.damaged) || !b.c.Damaged(b.object) {
		t.Fatalf("the name lost its file or the mark left")
	}
}

// A file of someone else's under the name the replacement uses stays,
// and so does the damaged name.
func TestRetireDamagedKeepsAForeignFileBesideTheName(t *testing.T) {
	b := newRetireBed(t)
	name, _ := b.modelName(t)
	if err := os.WriteFile(name+".oa-replacing", []byte("the person's own file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if removed, err := b.c.RetireDamaged(b.object, b.records); err != nil || len(removed) != 0 {
		t.Fatalf("removed %v (%v)", removed, err)
	}
	if got, err := os.ReadFile(name + ".oa-replacing"); err != nil || string(got) != "the person's own file" {
		t.Fatalf("the person's file changed: %q (%v)", got, err)
	}
}

// olderRepresentation, olderEntry and olderCatalogueFile are the catalogue
// reader of 0.9.0 (5cb45882b3) and preview .4 (7641e3c4e0), as they read an
// entry's file.
type olderRepresentation struct {
	Kind       string   `json:"kind"`
	Digest     string   `json:"digest"`
	Size       int64    `json:"size"`
	Path       string   `json:"path"`
	Identity   string   `json:"identity"`
	Entry      string   `json:"entry,omitempty"`
	Encodings  []string `json:"encodings,omitempty"`
	FillProven bool     `json:"fill_proven,omitempty"`
	Damaged    bool     `json:"damaged,omitempty"`
}

type olderEntry struct {
	Object          string                `json:"object"`
	Length          int64                 `json:"length"`
	PathReaders     bool                  `json:"path_readers"`
	Representations []olderRepresentation `json:"representations"`
}

type olderCatalogueFile struct {
	Version int `json:"version"`
	olderEntry
}

func olderCatalogueLookup(t *testing.T, c *Catalogue, object string) (olderEntry, bool) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(c.o.Dir, strings.TrimPrefix(object, "sha256:")+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var cf olderCatalogueFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cf); err != nil || cf.Version != 1 || cf.Object != object {
		return olderEntry{}, false
	}
	return cf.olderEntry, true
}

// Every entry this code writes, damaged, with a second name, and after the
// damaged file was replaced by a copy proven here, is read by the
// catalogue reader of 0.9.0 and preview .4: a person who goes back a
// version keeps the entry.
func TestRetiredEntriesReadByTheOlderCatalogue(t *testing.T) {
	b := newRetireBed(t)
	if e, ok := olderCatalogueLookup(t, b.c, b.object); !ok || !e.Representations[0].Damaged {
		t.Fatalf("the damaged entry reads as %+v (%v)", e, ok)
	}
	name, _ := b.modelName(t)
	if _, ok := olderCatalogueLookup(t, b.c, b.object); !ok {
		t.Fatal("the entry with a second name reads as none")
	}
	if removed, err := b.c.RetireDamaged(b.object, b.records); err != nil || len(removed) != 2 {
		t.Fatalf("removed %v (%v)", removed, err)
	}
	e, ok := olderCatalogueLookup(t, b.c, b.object)
	if !ok || !slices.ContainsFunc(e.Representations, func(r olderRepresentation) bool { return r.Path == name && !r.Damaged }) {
		t.Fatalf("the replaced entry reads as %+v (%v)", e, ok)
	}
}

// A damaged file a program wrote into keeps its bytes: once the new
// download is proven, the model's name leads to the proven copy and the
// written bytes stay beside it as <name>.damaged.
func TestRetireDamagedKeepsAWrittenFileAside(t *testing.T) {
	b := newRetireBed(t)
	written := []byte("bytes a program wrote!!")
	f, err := os.OpenFile(b.damaged, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(written, 0); err != nil {
		t.Fatal(err)
	}
	f.Close()
	fresh := filepath.Join(b.dir, "fresh.gguf")
	b.write(t, fresh)
	identity, err := identityOf(fresh)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.c.record(b.object, int64(len(b.text)), false,
		Representation{Kind: KindPlain, Digest: b.object, Size: int64(len(b.text)), Path: fresh, Identity: identity}); err != nil {
		t.Fatal(err)
	}
	b.proveHere(t, fresh)
	if removed, err := b.c.RetireDamaged(b.object, b.records); err != nil || len(removed) != 1 || removed[0] != b.damaged {
		t.Fatalf("removed %v (%v)", removed, err)
	}
	if _, err := os.Lstat(b.damaged); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the damaged name stayed: %v", err)
	}
	if got, err := os.ReadFile(b.damaged + ".damaged"); err != nil || !bytes.Equal(got, written) {
		t.Fatalf("the written bytes are %q (%v)", got, err)
	}
	if got, ok := b.c.Choose(nil, b.object, true); !ok || got.Path != fresh {
		t.Fatalf("chose %+v (%v)", got, ok)
	}
}

// writeInto writes over the damaged file's first bytes, as a program does,
// and answers what it wrote.
func (b *retireBed) writeInto(t *testing.T) []byte {
	t.Helper()
	written := []byte("bytes a program wrote!!")
	f, err := os.OpenFile(b.damaged, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt(written, 0); err != nil {
		t.Fatal(err)
	}
	return written
}

// With the first name gone, the bytes a program wrote into the damaged
// file stay under its other name moved aside, and that name leads to the
// proven copy.
func TestRetireDamagedKeepsAWrittenFileWhoseFirstNameIsGone(t *testing.T) {
	b := newRetireBed(t)
	name, fresh := b.modelName(t)
	written := b.writeInto(t)
	if err := os.Remove(b.damaged); err != nil {
		t.Fatal(err)
	}
	if _, err := b.c.RetireDamaged(b.object, b.records); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(name + ".damaged"); err != nil || !bytes.Equal(got, written) {
		t.Fatalf("the written bytes are %q (%v)", got, err)
	}
	if !sameFile(name, fresh) {
		t.Fatalf("the name leads elsewhere")
	}
}

// A written file whose <name>.damaged is taken goes to the next free name;
// nothing is overwritten. With every name taken it stays, and the cause is
// logged once however often it is tried.
func TestRetireDamagedTakesTheNextFreeNameAside(t *testing.T) {
	b := newRetireBed(t)
	_, fresh := b.modelName(t)
	written := b.writeInto(t)
	if err := os.WriteFile(b.damaged+".damaged", []byte("earlier"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 3; i <= maxAsideNames; i++ {
		if err := os.WriteFile(b.damaged+".damaged-"+strconv.Itoa(i), []byte("earlier"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var logged []string
	b.c.o.Logf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	if removed, err := b.c.RetireDamaged(b.object, b.records); err != nil || !slices.Contains(removed, b.damaged) {
		t.Fatalf("removed %v (%v); log %q", removed, err, logged)
	}
	if got, err := os.ReadFile(b.damaged + ".damaged-2"); err != nil || !bytes.Equal(got, written) {
		t.Fatalf("the written bytes are %q (%v)", got, err)
	}
	if got, _ := os.ReadFile(b.damaged + ".damaged"); string(got) != "earlier" {
		t.Fatalf("the earlier file was overwritten: %q", got)
	}

	c := newRetireBed(t)
	c.modelName(t)
	c.writeInto(t)
	for i := 1; i <= maxAsideNames; i++ {
		aside := c.damaged + ".damaged"
		if i > 1 {
			aside += "-" + strconv.Itoa(i)
		}
		if err := os.WriteFile(aside, []byte("earlier"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	logged = nil
	c.c.o.Logf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	for range 3 {
		if _, err := c.c.RetireDamaged(c.object, c.records); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(c.damaged); err != nil {
		t.Fatalf("the written file left: %v", err)
	}
	n := 0
	for _, l := range logged {
		if strings.Contains(l, "which a program wrote into:") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("the cause was logged %d times: %q", n, logged)
	}
	_ = fresh
}

// sameFile reports that a and b name one file, by file identity.
func sameFile(a, b string) bool {
	same, err := fileid.SameFile(a, b)
	return err == nil && same
}

// A damaged name that holds another file of the proven copy's size, on the
// copy's volume, where links are made, is no replaced name: the pass hashes
// no file to tell, and the name keeps its file.
func TestRetireDamagedHashesNoNameOnTheProvenCopysVolume(t *testing.T) {
	b := newRetireBed(t)
	name, _ := b.modelName(t)
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	other := bytes.Repeat([]byte{'x'}, len(b.text))
	if err := os.WriteFile(name, other, 0o600); err != nil {
		t.Fatal(err)
	}
	hashed := 0
	was := hashedFile
	hashedFile = func(path string) string {
		hashed++
		return was(path)
	}
	t.Cleanup(func() { hashedFile = was })
	if _, err := b.c.RetireDamaged(b.object, b.records); err != nil {
		t.Fatal(err)
	}
	if hashed != 0 {
		t.Fatalf("the pass hashed %d files", hashed)
	}
	if got, err := os.ReadFile(name); err != nil || !bytes.Equal(got, other) {
		t.Fatalf("the name holds %q (%v)", got, err)
	}
}

// A later name on a volume that does not report itself local keeps the
// damaged file: the name is not replaced, and the first name stays with it.
func TestRetireDamagedKeepsALaterNameOnANetworkVolume(t *testing.T) {
	b := newRetireBed(t)
	name, _ := b.modelName(t)
	was := localPath
	localPath = func(p string) error {
		if p == name {
			return errors.New("a network volume")
		}
		return was(p)
	}
	t.Cleanup(func() { localPath = was })
	if removed, err := b.c.RetireDamaged(b.object, b.records); err != nil || len(removed) != 0 {
		t.Fatalf("removed %v (%v)", removed, err)
	}
	if !sameFile(name, b.damaged) || !b.c.PlainDamaged(b.object, name) {
		t.Fatal("the later name lost its damaged file or its mark")
	}
}
