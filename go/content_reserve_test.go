package storage

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func digestFor(body []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(body)) }

// writeAt delivers body into a reserved Ref, as a writer holding the bytes does.
func writeReserved(t *testing.T, store *ContentStore, r Ref, body []byte) {
	t.Helper()
	f, err := os.OpenFile(store.Path(r), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func requireBlob(t *testing.T, store *ContentStore, digest string, body []byte) {
	t.Helper()
	found, ok := store.Find(digest)
	if !ok {
		t.Fatal("digest not committed")
	}
	got, err := os.ReadFile(store.Path(found))
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("committed bytes %q, %v", got, err)
	}
}

func incomingNames(t *testing.T, store *ContentStore) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(store.Root(), "incoming"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// Reserve(digest) holds ContentDigest's 1..128 bound (ruling
// 2026-11-28-r9-bounds, point 2). A 129-byte digest is not canonical and is
// refused before any effect.
func TestReserveRefusesDigestLongerThanBound(t *testing.T) {
	store, err := NewContentStore("bound", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	long := "sha256:" + strings.Repeat("a", 122)
	if len(long) != 129 {
		t.Fatalf("digest is %d bytes", len(long))
	}
	if _, err := store.Reserve(long, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Reserve of a 129-byte digest = %v, want the non-canonical refusal", err)
	}
	if names := incomingNames(t, store); len(names) != 0 {
		t.Fatalf("refused reservation left %v", names)
	}
}

// STO-W17: two writers of one digest each get a reservation of their own. One
// fails midway and discards; the other commits its bytes under the digest.
// The late writer's Commit discards its own reservation and acknowledges the
// blob, and Discard never reaches the blob or a shared reservation.
func TestReserveGivesEachWriterItsOwnReservation(t *testing.T) {
	store, err := NewContentStore("own", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("bytes two writers deliver at once")
	digest := digestFor(body)
	first, err := store.Reserve(digest, int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.Reserve(digest, int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	third, err := store.Reserve(digest, int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	if store.Path(first) == store.Path(second) || store.Path(second) == store.Path(third) {
		t.Fatal("writers share a reservation")
	}
	// A Place writer's shared reservation, still being delivered.
	shared, err := store.Place(digest, int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.Path(shared), body[:3], 0o600); err != nil {
		t.Fatal(err)
	}

	writeReserved(t, store, first, body[:7])
	writeReserved(t, store, second, body)
	writeReserved(t, store, third, body)
	if err := store.Discard(first); err != nil {
		t.Fatal(err)
	}
	if err := store.Discard(first); err != nil {
		t.Fatal("discarding again", err)
	}
	if info, err := os.Stat(store.Path(second)); err != nil || info.Size() != int64(len(body)) {
		t.Fatal("another writer's discard reached this reservation", err)
	}
	if err := store.Commit(second); err != nil {
		t.Fatal(err)
	}
	requireBlob(t, store, digest, body)
	if err := store.Commit(third); err != nil {
		t.Fatal("the later writer's commit", err)
	}
	if err := store.Commit(second); err != nil {
		t.Fatal("repeated commit", err)
	}
	requireBlob(t, store, digest, body)
	blob, _ := store.Find(digest)
	if err := store.Discard(blob); err != nil {
		t.Fatal(err)
	}
	if err := store.Discard(shared); err != nil {
		t.Fatal(err)
	}
	requireBlob(t, store, digest, body)
	if got, err := os.ReadFile(store.Path(shared)); err != nil || !bytes.Equal(got, body[:3]) {
		t.Fatal("a reserved writer touched the shared reservation", err)
	}
	names := incomingNames(t, store)
	if len(names) != 1 || names[0] != filepath.Base(store.Path(shared)) {
		t.Fatal("reservations or owner records remain", names)
	}
	again, err := store.Reserve(digest, int64(len(body)))
	if err != nil || store.Path(again) != store.Path(blob) {
		t.Fatal("a committed digest is reserved anew", err)
	}
}

// staleOwner writes an owner record naming a process that no longer runs: this
// process's id under another creation time.
func staleOwner(t *testing.T, reservation string, size int64) {
	t.Helper()
	o := currentOwner(size)
	o.Birth = "stopped-" + o.Birth
	if err := writeOwner(reservation+ownerSuffix, o); err != nil {
		t.Fatal(err)
	}
}

// STO-W18: a read-only shared reservation a stopped writer left between its
// flush and its rename is hashed at the next Reserve. Matching bytes are
// published without a new delivery; others are removed and a new writer
// commits the digest.
func TestReserveRecoversReadOnlySharedReservation(t *testing.T) {
	for _, matching := range []bool{true, false} {
		t.Run(fmt.Sprint("matching=", matching), func(t *testing.T) {
			store, err := NewContentStore("legacy", t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			body := []byte("bytes a crashed writer flushed and marked")
			digest := digestFor(body)
			left := append([]byte(nil), body...)
			if !matching {
				left[0] ^= 0xff
			}
			shared, err := store.Place(digest, int64(len(body)))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(store.Path(shared), left, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := markReadOnly(store.Path(shared)); err != nil {
				t.Fatal(err)
			}
			r, err := store.Reserve(digest, int64(len(body)))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(store.Path(shared)); !os.IsNotExist(err) {
				t.Fatal("the read-only shared reservation stays", err)
			}
			if matching {
				requireBlob(t, store, digest, body)
				if found, _ := store.Find(digest); store.Path(r) != store.Path(found) {
					t.Fatal("Reserve did not answer the published blob")
				}
				return
			}
			if _, ok := store.Find(digest); ok {
				t.Fatal("unverified bytes were published")
			}
			writeReserved(t, store, r, body)
			if err := store.Commit(r); err != nil {
				t.Fatal(err)
			}
			requireBlob(t, store, digest, body)
			if names := incomingNames(t, store); len(names) != 0 {
				t.Fatal("reservations remain", names)
			}
		})
	}
}

// STO-W18: a stopped writer's full-size reservation is published at the next
// Reserve when it hashes to the digest, and a wrong one is removed.
func TestReserveRecoversStoppedWritersFullReservation(t *testing.T) {
	store, err := NewContentStore("stopped", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("a full delivery whose writer stopped before commit")
	digest := digestFor(body)
	wrong := append([]byte(nil), body...)
	wrong[1] ^= 0xff
	var left []string
	for _, bytes := range [][]byte{wrong, body} {
		token, _ := newToken()
		path := store.reservation(hexOf(digest), token)
		staleOwner(t, path, int64(len(body)))
		if err := os.WriteFile(path, bytes, 0o600); err != nil {
			t.Fatal(err)
		}
		left = append(left, path)
	}
	// Opening the store keeps full-size reservations for the next Reserve.
	reopened, err := NewContentStore("stopped", store.Root())
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range left {
		if _, err := os.Stat(path); err != nil {
			t.Fatal("store open removed a full-size reservation", err)
		}
	}
	if _, err := reopened.Reserve(digest, int64(len(body))); err != nil {
		t.Fatal(err)
	}
	requireBlob(t, reopened, digest, body)
	if names := incomingNames(t, reopened); len(names) != 0 {
		t.Fatal("recovered reservations remain", names)
	}
}

const helperEnv = "OA_STORAGE_RESERVATION_HELPER"

// TestReservationHelperProcess is the other process of the store-open test:
// it runs until its standard input closes.
func TestReservationHelperProcess(t *testing.T) {
	if os.Getenv(helperEnv) != "1" {
		t.Skip("helper process only")
	}
	buf := make([]byte, 1)
	_, _ = os.Stdin.Read(buf)
}

// STO-W18: opening a store removes a stopped writer's partial reservation and
// its owner record, and keeps another live process's reservation.
func TestStoreOpenRemovesStoppedPartialReservations(t *testing.T) {
	helper := exec.Command(os.Args[0], "-test.run=^TestReservationHelperProcess$")
	helper.Env = append(os.Environ(), helperEnv+"=1")
	stdin, err := helper.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stdin.Close()
		_ = helper.Wait()
	}()
	birth, state := processBirth(helper.Process.Pid)
	if state != processRunning || birth == "" {
		t.Skip("this platform reads no process creation time")
	}
	store, err := NewContentStore("open", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("a delivery that stopped halfway")
	digest := digestFor(body)
	size := int64(len(body))

	stoppedToken, _ := newToken()
	stopped := store.reservation(hexOf(digest), stoppedToken)
	staleOwner(t, stopped, size)
	if err := os.WriteFile(stopped, body[:5], 0o600); err != nil {
		t.Fatal(err)
	}
	orphanToken, _ := newToken()
	orphan := store.reservation(hexOf(digest), orphanToken)
	staleOwner(t, orphan, size)

	liveToken, _ := newToken()
	live := store.reservation(hexOf(digest), liveToken)
	o := currentOwner(size)
	o.PID, o.Birth = helper.Process.Pid, birth
	if err := writeOwner(live+ownerSuffix, o); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(live, body[:5], 0o600); err != nil {
		t.Fatal(err)
	}
	// An old file of another host counts as live until its lifetime passes.
	remoteToken, _ := newToken()
	remote := store.reservation(hexOf(digest), remoteToken)
	o.Host = "another-host-" + o.Host
	if err := writeOwner(remote+ownerSuffix, o); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(remote, body[:5], 0o600); err != nil {
		t.Fatal(err)
	}
	// A shared reservation of a live Place writer stays.
	shared := store.incoming(hexOf(digest))
	if err := os.WriteFile(shared, body[:5], 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := NewContentStore("open", store.Root()); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{stopped, stopped + ownerSuffix, orphan + ownerSuffix} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Fatal("a stopped writer's file stays", filepath.Base(gone), err)
		}
	}
	for _, kept := range []string{live, live + ownerSuffix, remote, remote + ownerSuffix, shared} {
		if got, err := os.ReadFile(kept); err != nil || !strings.HasSuffix(kept, ownerSuffix) && !bytes.Equal(got, body[:5]) {
			t.Fatal("a live writer's file was touched", filepath.Base(kept), err)
		}
	}

	// A live process's full-size reservation stays through another writer's
	// Reserve of the digest.
	fullToken, _ := newToken()
	full := store.reservation(hexOf(digest), fullToken)
	o = currentOwner(size)
	o.PID, o.Birth = helper.Process.Pid, birth
	if err := writeOwner(full+ownerSuffix, o); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, body, 0o600); err != nil {
		t.Fatal(err)
	}
	another, err := store.Reserve(digest, size)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := store.Find(digest); ok {
		t.Fatal("a live writer's reservation was published")
	}
	if got, err := os.ReadFile(full); err != nil || !bytes.Equal(got, body) {
		t.Fatal("a live writer's full reservation was touched", err)
	}
	if err := store.Discard(another); err != nil {
		t.Fatal(err)
	}
	// Past its lifetime, the other host's writer counts as stopped.
	old := time.Now().Add(-2 * unattendedLifetime)
	for _, path := range []string{remote, remote + ownerSuffix} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := NewContentStore("open", store.Root()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(remote); !os.IsNotExist(err) {
		t.Fatal("another host's idle partial reservation stays", err)
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatal("the live writer's reservation was removed", err)
	}

	// Once the other process stops, its partial reservation goes at open.
	stdin.Close()
	_ = helper.Wait()
	if _, err := NewContentStore("open", store.Root()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(live); !os.IsNotExist(err) {
		t.Fatal("a stopped process's partial reservation stays", err)
	}
	if _, err := os.Stat(shared); err != nil {
		t.Fatal("the shared reservation was removed", err)
	}
}

// STO-W17: publication never replaces a blob another writer committed, and a
// Ref naming no reservation of this store commits nothing.
func TestCommitLeavesOtherBytesAlone(t *testing.T) {
	store, err := NewContentStore("exclusive", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("committed first by another writer")
	digest := digestFor(body)
	blob := store.blob(hexOf(digest))
	if err := os.WriteFile(blob, body, 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(blob)
	if err != nil {
		t.Fatal(err)
	}
	late := filepath.Join(store.Root(), "incoming", "late")
	if err := os.WriteFile(late, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := publishExclusive(late, blob); !errors.Is(err, fs.ErrExist) {
		t.Fatal("publication over a committed blob", err)
	}
	if after, err := os.Stat(blob); err != nil || !os.SameFile(before, after) {
		t.Fatal("the committed blob was replaced", err)
	}

	other := []byte("bytes a Place writer is still delivering")
	otherDigest := digestFor(other)
	shared, err := store.Place(otherDigest, int64(len(other)))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.Path(shared), other[:4], 0o600); err != nil {
		t.Fatal(err)
	}
	forged := NewRef(store.Name(), otherDigest, filepath.Join(store.Root(), "incoming", "elsewhere"), int64(len(other)))
	if err := store.Commit(forged); !errors.Is(err, ErrNotFound) {
		t.Fatal("a foreign locator committed", err)
	}
	blobRef := NewRef(store.Name(), otherDigest, store.blob(hexOf(otherDigest)), int64(len(other)))
	if err := store.Commit(blobRef); !errors.Is(err, ErrNotFound) {
		t.Fatal("a blob Ref without its blob committed", err)
	}
	if _, ok := store.Find(otherDigest); ok {
		t.Fatal("a shared reservation was published through another Ref")
	}
	if got, err := os.ReadFile(store.Path(shared)); err != nil || !bytes.Equal(got, other[:4]) {
		t.Fatal("the shared reservation was touched", err)
	}
}

// STO-W17: a blob another writer commits while this writer flushes keeps its
// identity; this writer's Commit discards its reservation and acknowledges.
func TestCommitAcknowledgesABlobCommittedDuringItsFlush(t *testing.T) {
	store, err := NewContentStore("race", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("committed by another writer mid-flush")
	digest := digestFor(body)
	r, err := store.Reserve(digest, int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	writeReserved(t, store, r, body)
	blob := store.blob(hexOf(digest))
	saved := syncFile
	t.Cleanup(func() { syncFile = saved })
	var before os.FileInfo
	syncFile = func(f *os.File) error {
		if err := os.WriteFile(blob, body, 0o600); err != nil {
			t.Fatal(err)
		}
		var err error
		if before, err = os.Stat(blob); err != nil {
			t.Fatal(err)
		}
		return saved(f)
	}
	if err := store.Commit(r); err != nil {
		t.Fatal(err)
	}
	requireBlob(t, store, digest, body)
	if names := incomingNames(t, store); len(names) != 0 {
		t.Fatal("the late writer's reservation stays", names)
	}
	if after, err := os.Stat(blob); err != nil || !os.SameFile(before, after) {
		t.Fatal("the blob changed", err)
	}
}

// linkPublish, the fallback where no exclusive rename exists, refuses an
// existing blob and otherwise moves the name.
func TestLinkPublishRefusesAnExistingBlob(t *testing.T) {
	dir := t.TempDir()
	from, to := filepath.Join(dir, "from"), filepath.Join(dir, "to")
	if err := os.WriteFile(from, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := linkPublish(from, to); !errors.Is(err, fs.ErrExist) {
		t.Fatal("published over an existing blob", err)
	}
	if got, _ := os.ReadFile(to); string(got) != "old" {
		t.Fatal("the existing blob changed")
	}
	if err := os.Remove(to); err != nil {
		t.Fatal(err)
	}
	if err := linkPublish(from, to); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(from); !os.IsNotExist(err) {
		t.Fatal("the reservation name stays", err)
	}
	if got, _ := os.ReadFile(to); string(got) != "new" {
		t.Fatal("the published bytes differ")
	}
}

// Owner records name the machine beside the host name where the platform
// reports a machine id, and carry no raw id.
func TestOwnerHostNamesTheMachine(t *testing.T) {
	id := machineID()
	host := currentOwner(0).Host
	if id == "" {
		t.Skip("this platform reports no machine id")
	}
	if !strings.Contains(host, "/") || strings.Contains(host, id) {
		t.Fatalf("owner host %q", host)
	}
}

// A second writer commits while another reads its owner record. The blob is
// there, so the commit succeeds whatever the reader holds open.
func TestALateCommitSucceedsWhileItsOwnerRecordIsRead(t *testing.T) {
	store, err := NewContentStore("test", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("bytes two writers deliver")
	digest := digestFor(body)
	var refs [2]Ref
	for i := range refs {
		if refs[i], err = store.Reserve(digest, int64(len(body))); err != nil {
			t.Fatal(err)
		}
		writeReserved(t, store, refs[i], body)
	}
	if err := store.Commit(refs[0]); err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(store.Path(refs[1]) + ownerSuffix)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if err := store.Commit(refs[1]); err != nil {
		t.Fatal(err)
	}
	requireBlob(t, store, digest, body)
}
