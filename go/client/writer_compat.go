package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"os"

	"github.com/openabstractions/abstraction-storage/go/digest"
)

// WriteBytes stores data under its SHA-256 digest.
//
// Deprecated: use Writer.Write.
func (w *Writer) WriteBytes(ctx context.Context, request string, data []byte) (Stored, error) {
	sum := sha256.Sum256(data)
	return w.Write(ctx, request, digest.Hex(sum[:]), bytes.NewReader(data), int64(len(data)))
}

// WriteFile stores the file at path under its SHA-256 digest. The file must
// remain unchanged through hashing and upload.
//
// Deprecated: use Writer.Write.
func (w *Writer) WriteFile(ctx context.Context, request, path string) (Stored, error) {
	file, err := os.Open(path)
	if err != nil {
		return Stored{}, err
	}
	//unchecked: releasing a read-only descriptor cannot change the upload result
	defer file.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, file)
	if err != nil {
		return Stored{}, err
	}
	return w.Write(ctx, request, digest.Hex(hash.Sum(nil)), file, size)
}
