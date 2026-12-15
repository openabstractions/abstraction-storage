package service

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// beginsDuringAHeldWrite starts n Begins of other subjects while the first
// one's record write is held, and returns their answers and the release.
func beginsDuringAHeldWrite(t *testing.T, k writerCase, n int) (chan string, func()) {
	t.Helper()
	k.recordStore.entered = make(chan struct{}, 1)
	release := make(chan struct{})
	k.recordStore.hold.Store(&release)
	answers := make(chan string, n+1)
	begin := func(i int) {
		c := k.c
		c.scope = fmt.Sprintf("account-program-%d", i)
		r, _ := c.Begin(fmt.Sprintf("group-save-%010d", i), named([]byte{byte(i)}), 1)
		answers <- r.Outcome.String()
	}
	go begin(0)
	<-k.recordStore.entered
	for i := 1; i <= n; i++ {
		go begin(i)
	}
	return answers, func() { close(release) }
}

// Begins whose records are saved while another write runs share one later
// write, and none answers before a write holding its record is done.
func TestWriterRecordSavesArrivingTogetherShareOneWrite(t *testing.T) {
	k := newWriterCase(t, 100)
	before, base := k.recordStore.writes.Load(), k.w.saver.offered()
	answers, release := beginsDuringAHeldWrite(t, k, 6)
	select {
	case got := <-answers:
		t.Fatalf("a Begin answered %s before its record was written", got)
	default:
	}
	// The six offers queue behind the held write; then one more write
	// carries all of them.
	k.w.saver.awaitOffers(base, 7)
	select {
	case got := <-answers:
		t.Fatalf("a Begin answered %s before its record was written", got)
	default:
	}
	release()
	for range 7 {
		if got := <-answers; got != "started" {
			t.Fatalf("Begin answered %s", got)
		}
	}
	if writes := k.recordStore.writes.Load() - before; writes != 2 {
		t.Fatalf("seven Begins made %d record writes, want 2", writes)
	}
}

// A failed write fails every save that was waiting for it.
func TestWriterRecordFailedWriteFailsEveryWaiter(t *testing.T) {
	k := newWriterCase(t, 100)
	base := k.w.saver.offered()
	answers, release := beginsDuringAHeldWrite(t, k, 3)
	k.w.saver.awaitOffers(base, 4)
	k.recordStore.fail.Store(true)
	release()
	for range 4 {
		if got := <-answers; got != "unavailable" {
			t.Fatalf("a Begin answered %s after its record write failed", got)
		}
	}
}

// A process killed while it saves records leaves a file the next lifetime
// reads: the older or the newer state, never a torn one.
func TestWriterRecordsSurviveAKilledWriter(t *testing.T) {
	if dir := os.Getenv("OA_TEST_RECORDS_KILL_DIR"); dir != "" {
		k := newWriterCase(t, 100)
		k.records = filepath.Join(dir, "writer-records.json")
		k.restart(t, time.Now)
		for i := 0; ; i++ {
			c := k.c
			c.scope = fmt.Sprintf("account-program-%d", i%64)
			go c.Begin(fmt.Sprintf("killed-save-%010d", i), named([]byte(fmt.Sprint(i))), 1)
			if i == 64 {
				fmt.Println("saving")
			}
		}
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestWriterRecordsSurviveAKilledWriter$")
	cmd.Env = append(os.Environ(), "OA_TEST_RECORDS_KILL_DIR="+dir)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line := make([]byte, len("saving"))
	if _, err := out.Read(line); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	//unchecked: a killed process exits with an error
	cmd.Wait()
	records := filepath.Join(dir, "writer-records.json")
	next := newWriterCase(t, 100)
	next.records = records
	next.restart(t, time.Now)
}

// A save whose state equals the file on disk writes nothing.
func TestWriterRecordUnchangedStateWritesNothing(t *testing.T) {
	k := newWriterCase(t, 100)
	w := k.w
	first, err := w.saver.offer([]byte(`{"same":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.saver.wait(w.recordStore, w.recordPath, first); err != nil {
		t.Fatal(err)
	}
	before := k.recordStore.writes.Load()
	again, err := w.saver.offer([]byte(`{"same":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.saver.wait(w.recordStore, w.recordPath, again); err != nil {
		t.Fatal(err)
	}
	if writes := k.recordStore.writes.Load() - before; writes != 0 {
		t.Fatalf("an unchanged state made %d record writes", writes)
	}
}
