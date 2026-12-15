package service

import (
	"bytes"
	"context"
	"io"
	"testing"

	api "github.com/openabstractions/abstraction-storage/go/abstraction/storage/content"
	"github.com/openabstractions/abstraction-storage/go/abstraction/storage/recipes"
)

// pieceReader hands out its bytes and records the largest read asked of it.
type pieceReader struct {
	r       io.Reader
	largest int
	reads   int
}

func (p *pieceReader) Read(b []byte) (int, error) {
	p.reads++
	p.largest = max(p.largest, len(b))
	return p.r.Read(b)
}

func TestStoreReadsItsInputPieceByPiece(t *testing.T) {
	k := newWriterCase(t, 1<<22)
	writer := &api.ContentWriterDispatcher{Handler: k.c}
	body := bytes.Repeat([]byte("piece-by-piece "), 20000)
	data := &pieceReader{r: bytes.NewReader(body)}
	out, err := recipes.Store(context.Background(), writer, recipes.StoreInput{Request: "store-recipe-request-1", Digest: named(body), Size: int64(len(body)), Data: data})
	if err != nil || out.Begun != api.BeginOutcomeStarted {
		t.Fatalf("store: %+v, %v", out, err)
	}
	if data.largest > MaxAppendBytes || data.reads < len(body)/MaxAppendBytes {
		t.Fatalf("the input was not read piece by piece: largest read %d, %d reads", data.largest, data.reads)
	}
	if _, ok := k.store.Find(named(body)); !ok {
		t.Fatal("the stored object is missing")
	}
	again := &pieceReader{r: bytes.NewReader(body)}
	out, err = recipes.Store(context.Background(), writer, recipes.StoreInput{Request: "store-recipe-request-2", Digest: named(body), Size: int64(len(body)), Data: again})
	if err != nil || out.Begun == api.BeginOutcomeStarted || again.reads != 0 {
		t.Fatalf("a held object was sent again: %+v, %v, %d reads", out, err, again.reads)
	}
}
