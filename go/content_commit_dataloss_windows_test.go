package storage

import (
	"os"
	"testing"
)

// A remover takes the committed blob after a held blob refused the
// replacement: the delivered reservation stays, because it is the only copy.
func TestContentCommitKeepsTheReservationWhenTheHeldBlobGoes(t *testing.T) {
	store, ref, digest := placeFixture(t)
	body := []byte("flushed bytes")
	if err := store.Commit(ref); err != nil {
		t.Fatal(err)
	}
	from := store.Path(ref)
	if err := os.WriteFile(from, body, 0o600); err != nil {
		t.Fatal(err)
	}
	blob := store.blob(hexOf(digest))
	release := blockReservationOpen(t, blob)
	old := statReservation
	calls := 0
	statReservation = func(path string) (os.FileInfo, error) {
		if path == from {
			calls++
			if calls == 2 {
				release()
				if err := store.Remove(digest); err != nil {
					t.Error(err)
				}
			}
		}
		return old(path)
	}
	t.Cleanup(func() { statReservation = old })
	err := store.Commit(ref)
	if err == nil {
		requireSealed(t, store, digest, body)
		return
	}
	got, readErr := os.ReadFile(from)
	if readErr != nil || string(got) != string(body) {
		t.Fatalf("commit answered %v and the delivered bytes are gone: %q %v", err, got, readErr)
	}
}

// A held blob shorter than the delivered reservation is no committed copy of
// it: the commit keeps the reservation and does not report success.
func TestContentCommitKeepsTheReservationBesideAShortHeldBlob(t *testing.T) {
	store, ref, digest := placeFixture(t)
	body := []byte("flushed bytes")
	if err := store.Commit(ref); err != nil {
		t.Fatal(err)
	}
	blob := store.blob(hexOf(digest))
	if err := clearReadOnly(blob); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blob, body[:4], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := markReadOnly(blob); err != nil {
		t.Fatal(err)
	}
	from := store.Path(ref)
	if err := os.WriteFile(from, body, 0o600); err != nil {
		t.Fatal(err)
	}
	release := blockReservationOpen(t, blob)
	err := store.Commit(ref)
	release()
	if err == nil {
		got, _ := os.ReadFile(blob)
		if string(got) != string(body) {
			t.Fatalf("commit reported success over the short blob %q", got)
		}
		return
	}
	got, readErr := os.ReadFile(from)
	if readErr != nil || string(got) != string(body) {
		t.Fatalf("commit answered %v and the delivered bytes are gone: %q %v", err, got, readErr)
	}
}

// A reader holding the committed blob without delete sharing keeps a second
// commit of the same digest from replacing it; the commit reports that blob.
func TestContentCommitKeepsABlobAReaderHolds(t *testing.T) {
	store, ref, digest := placeFixture(t)
	body := []byte("flushed bytes")
	if err := store.Commit(ref); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.Path(ref), body, 0o600); err != nil {
		t.Fatal(err)
	}
	release := blockReservationOpen(t, store.blob(hexOf(digest)))
	defer release()
	if err := store.Commit(ref); err != nil {
		t.Fatalf("commit answered %v while a reader held the blob", err)
	}
	release()
	requireSealed(t, store, digest, body)
}
