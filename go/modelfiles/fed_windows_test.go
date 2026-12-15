package modelfiles

import (
	"context"
	"path/filepath"
	"testing"
)

// A fed fill's hash workers run beside the decode: the whole-object hash
// has passed the first span before the decoder places the rest, and the
// check then passes and writes the record.
func TestFirstMeetingHashOverlapsFill(t *testing.T) {
	src, data := decodedSource(t)
	var spans []string
	for at := 0; at < len(data); at += ChunkSize {
		spans = append(spans, sum(data[at:min(at+ChunkSize, len(data))]))
	}
	if len(spans) < 2 {
		t.Fatalf("the payload holds %d spans; the test needs two or more", len(spans))
	}
	r, err := OpenSpanRecords(filepath.Join(t.TempDir(), "records"))
	if err != nil {
		t.Fatal(err)
	}
	firstHashed := make(chan struct{})
	fedHashed = func(whole bool, span int) {
		if whole && span == 0 {
			close(firstHashed)
		}
	}
	t.Cleanup(func() { fedHashed = nil })
	ctx := t.Context()
	decode := func(_ context.Context, view []byte, _ []string, feed *SpanFeed) (func(int) func([]byte), error) {
		copy(view[:ChunkSize], data[:ChunkSize])
		feed.Done(0)
		select {
		case <-firstHashed:
		case <-ctx.Done():
			t.Error("the whole-object hash did not reach the first span while the fill ran")
			return nil, ctx.Err()
		}
		copy(view[ChunkSize:], data[ChunkSize:])
		return nil, nil
	}
	s, err := r.FillAdmittedFed(context.Background(), src, digestOf(data), spans, decode, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Check(ctx); err != nil || !s.Proven() {
		t.Fatalf("Check: %v, proven %v", err, s.Proven())
	}
	if _, ok := r.Lookup(digestOf(data)); !ok {
		t.Fatal("the passing check wrote no span record")
	}
}
