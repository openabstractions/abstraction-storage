package modelpack

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openabstractions/abstraction-identity/fileid"
)

// removeSettled packs data, proves a fill from its package and lets the
// runtime's catalogue remove the plain file, as replace_plain does.
func removeSettled(t *testing.T, b *storeBed, l *Loader, data []byte) (IngestFile, IngestResult) {
	t.Helper()
	f, r := b.pack(t, "model.safetensors", data)
	if r.Outcome != IngestPacked {
		t.Fatalf("outcome %+v; log:\n%s", r, b.logs)
	}
	rep := mustPackage(t, l, f.Digest)
	s, _, err := l.Fill(context.Background(), rep, f.Digest, int64(len(data)), nil)
	if err != nil {
		t.Fatal(err)
	}
	l.Prove(s, rep, nil)
	s.Close()
	l.Wait()
	if removed, err := b.runtime.Settle(); err != nil || !slices.Equal(removed, []string{f.Path}) {
		t.Fatalf("settle removed %v (%v); log:\n%s", removed, err, b.logs)
	}
	return f, r
}

// INF-MP16 ("A plain file that left"): a load that cannot fill a section
// after the plain file left decodes the package again into a plain file
// where the file was placed. The bytes are the object's, the file is
// recorded as read by path, and the runtime's settle pass keeps it from
// then on. A second restore finds the file standing and replaces nothing.
func TestRestorePlainDecodesTheLeftFileAgain(t *testing.T) {
	b := newStoreBed(t, true)
	data := bf16Model()
	l := b.loader(t, mainsIdleConditions{})
	f, _ := removeSettled(t, b, l, data)
	pinned, err := l.RestorePlain(context.Background(), f.Digest, f.Path, int64(len(data)), "the PyTorch engine without sections")
	if err != nil {
		t.Fatalf("restore: %v; log:\n%s", err, b.logs)
	}
	// The restored file comes back pinned: no other writer opens it while
	// the caller lends it.
	if w, err := os.OpenFile(f.Path, os.O_WRONLY, 0); err == nil {
		w.Close()
		t.Fatal("the restored file was writable while pinned")
	}
	pinned.Close()
	got, err := os.ReadFile(f.Path)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the restored file differs (%v)", err)
	}
	e, _ := b.runtime.Lookup(f.Digest)
	if !e.PathReaders || !e.Has(KindPlain) {
		t.Fatalf("entry after the restore %+v", e)
	}
	if removed, _ := b.runtime.Settle(); len(removed) != 0 {
		t.Fatalf("a restored plain file was removed again: %v", removed)
	}
	if _, err := l.RestorePlain(context.Background(), f.Digest, f.Path, int64(len(data)), "x"); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("a second restore over a standing file: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(f.Path), restoreTemp+"*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
	if !strings.Contains(b.logs.String(), "decoded again from package") {
		t.Fatalf("log:\n%s", b.logs)
	}
}

// INF-MP16: a package a proof found damaged is never decoded into a plain
// file; the restore is ErrNoPackage and writes nothing.
func TestRestorePlainRefusesADamagedPackage(t *testing.T) {
	b := newStoreBed(t, true)
	data := bf16Model()
	l := b.loader(t, mainsIdleConditions{})
	f, r := removeSettled(t, b, l, data)
	if err := b.runtime.MarkDamaged(r.Admission.Archive, f.Digest); err != nil {
		t.Fatal(err)
	}
	if _, err := l.RestorePlain(context.Background(), f.Digest, f.Path, int64(len(data)), "x"); !errors.Is(err, ErrNoPackage) {
		t.Fatalf("restore from a damaged package: %v", err)
	}
	if _, err := os.Lstat(f.Path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a file stands: %v", err)
	}
}

// INF-MP16: bytes of another digest found while decoding mark the package
// damaged, and the partly written file leaves.
func TestRestorePlainFindsDamage(t *testing.T) {
	b := newStoreBed(t, true)
	data := bf16Model()
	l := b.loader(t, mainsIdleConditions{})
	f, r := removeSettled(t, b, l, data)
	read, err := ReadZip(r.Package)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(read.Files[0].Index.Chunks, func(c ChunkEntry) bool { return c.Encoding == EncodingStored })
	if i < 0 {
		t.Fatal("no stored unit")
	}
	raw, err := os.ReadFile(r.Package)
	if err != nil {
		t.Fatal(err)
	}
	raw[read.Files[0].Extent.Offset+read.Files[0].Index.Chunks[i].PackedOffset] ^= 0xff
	writeInPlace(t, r.Package, raw)
	fresh := b.loader(t, mainsIdleConditions{})
	if _, err := fresh.RestorePlain(context.Background(), f.Digest, f.Path, int64(len(data)), "x"); err == nil {
		t.Fatal("a damaged package was restored")
	}
	if _, err := os.Lstat(f.Path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a file stands: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(f.Path), restoreTemp+"*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
	if _, ok := fresh.Package(f.Digest); ok {
		t.Fatalf("the damaged package is still chosen; log:\n%s", b.logs)
	}
}

// INF-MP16 ("Recorded path readers"): an engine that reads a model with no
// content pin names its path alone. Every entry holding that file, under
// the same name or as a hard link, is recorded as read by path; a file no
// entry holds records nothing.
func TestRecordPathReadOfFindsTheFileByIdentity(t *testing.T) {
	b := newStoreBed(t, true)
	data := bf16Model()
	f, _ := b.pack(t, "model.safetensors", data)
	l := b.loader(t, mainsIdleConditions{})
	link := filepath.Join(b.models, "chat-link.safetensors")
	if err := os.Link(f.Path, link); err != nil {
		t.Fatal(err)
	}
	l.ReadsByPathAt(link, "llama-server")
	e, _ := b.runtime.Lookup(f.Digest)
	if !e.PathReaders || !slices.ContainsFunc(e.Representations, func(r Representation) bool { return r.Kind == KindPlain && r.Path == link }) {
		t.Fatalf("entry %+v; log:\n%s", e, b.logs)
	}
	other := filepath.Join(b.models, "other.bin")
	if err := os.WriteFile(other, data, 0o600); err != nil {
		t.Fatal(err)
	}
	objects, err := b.runtime.RecordPathReadOf(other)
	if err != nil || len(objects) != 0 {
		t.Fatalf("a copy no entry holds recorded %v (%v)", objects, err)
	}
	// Another file put at a recorded name holds bytes nobody hashed: the
	// entry reads path readers, and no representation takes its identity.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(link, data, 0o600); err != nil {
		t.Fatal(err)
	}
	identity, err := identityOf(link)
	if err != nil {
		t.Fatal(err)
	}
	if objects, err := b.runtime.RecordPathReadOf(link); err != nil || len(objects) != 1 {
		t.Fatalf("a recorded name recorded %v (%v)", objects, err)
	}
	e, _ = b.runtime.Lookup(f.Digest)
	if !e.PathReaders || slices.ContainsFunc(e.Representations, func(r Representation) bool { return r.Identity == identity }) {
		t.Fatalf("an unhashed file was recorded under the digest: %+v", e)
	}
}

// INF-MP16: a restore asks for the file's size and a margin on its folder's
// volume before it writes, and a volume without room refuses it with
// nothing written.
func TestRestorePlainNeedsRoom(t *testing.T) {
	b := newStoreBed(t, true)
	data := bf16Model()
	l := b.loader(t, mainsIdleConditions{})
	f, _ := removeSettled(t, b, l, data)
	full, err := OpenLoader(b.root, LoaderOptions{Context: t.Context(), Name: "full", Conditions: mainsIdleConditions{}, Logf: b.logs.logf,
		CheckSpace: func(string, int64) error { return errors.New("the volume is full") }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := full.RestorePlain(context.Background(), f.Digest, f.Path, int64(len(data)), "x"); err == nil {
		t.Fatal("a full volume was written")
	}
	if _, err := os.Lstat(f.Path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a file stands: %v", err)
	}
	if err := freeSpace(filepath.Dir(f.Path), 1<<62); err == nil {
		t.Fatal("the volume answered four exabytes free")
	}
}

// Security findings of stage P (region loans): a region lent with no hash
// is proved after the loan from disk, and a proven region is reported to
// the catalogue; other bytes mark the package damaged and call the
// borrowers' restart. A package off a local volume is never lent as a
// region.
func TestRegionIsProvedAfterItsLoan(t *testing.T) {
	b := newStoreBed(t, true)
	data := randomBytes(3<<20+12345, 92)
	object := digestOf(data)
	var buf bytes.Buffer
	if _, err := WriteZip(&buf, []ArchiveSource{{Path: "model.bin", Data: data}}, fast, nil); err != nil {
		t.Fatal(err)
	}
	pack := filepath.Join(t.TempDir(), "stored.oa.zip")
	if err := os.WriteFile(pack, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := Admit(context.Background(), b.adm, b.recs, pack, AdmitOptions{Object: object})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.runtime.RecordAdmitted(b.adm, b.recs, a.Archive, object); err != nil {
		t.Fatal(err)
	}
	l := b.loader(t, mainsIdleConditions{})
	rep := mustPackage(t, l, object)
	region, err := l.Region(rep, object)
	if err != nil {
		t.Fatal(err)
	}
	l.ProveRegion(rep, object, func(err error) { t.Errorf("damaged: %v", err) })
	l.Wait()
	region.Close()
	e, _ := b.runtime.Lookup(object)
	if i := slices.IndexFunc(e.Representations, func(r Representation) bool { return r.Kind == KindArchive }); i < 0 || !e.Representations[i].FillProven {
		t.Fatalf("entry %+v; log:\n%s", e, b.logs)
	}

	raw := bytes.Clone(buf.Bytes())
	read, err := ReadZip(pack)
	if err != nil {
		t.Fatal(err)
	}
	raw[read.Files[0].Extent.Offset+100] ^= 0xff
	writeInPlace(t, pack, raw)
	var damaged error
	fresh := b.loader(t, mainsIdleConditions{})
	fresh.ProveRegion(rep, object, func(err error) { damaged = err })
	fresh.Wait()
	if damaged == nil {
		t.Fatalf("a changed region proved; log:\n%s", b.logs)
	}
	if _, ok := fresh.Package(object); ok {
		t.Fatal("the damaged package is still chosen")
	}

	if err := localVolume(nil, `\\server\share\stored.oa.zip`); !errors.Is(err, fileid.ErrNotLocalPath) {
		t.Fatalf("a share path: %v", err)
	}
}
