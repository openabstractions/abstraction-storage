package modelfiles

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/openabstractions/abstraction-identity/go/privatedir"
	"github.com/openabstractions/abstraction-identity/go/recordfile"
)

// SpanRecord is OA's own record of an object (INF-MS7): its "sha256:"
// digest, its length and the hex SHA-256 of each ChunkSize span of its
// bytes, made when OA hashed every byte of the object.
//
// Bindings are the FileBindings of the files a hash read the object's
// bytes from, one per file: a reader trusts the record for a file only
// while the file reads one of them (Holds). Two copies of a model each keep
// their own.
type SpanRecord struct {
	Digest   string   `json:"digest"`
	Length   int64    `json:"length"`
	Spans    []string `json:"spans"`
	Bindings []string `json:"bindings,omitempty"`
}

// Holds reports that binding is one the record was proven for.
func (r SpanRecord) Holds(binding string) bool {
	return binding != "" && slices.Contains(r.Bindings, binding)
}

// bindingFile is the part of a binding that names the file, without the
// stamp a write changes: the record keeps one binding per file.
func bindingFile(b string) string {
	if f := strings.SplitN(b, ":", 4); len(f) == 4 {
		return strings.Join(f[:3], ":")
	}
	return b
}

// BindingJournaled reports that a binding changes with every write of its
// file: a POSIX one, whose change time no program sets, or a Windows one
// carrying its file system's change journal. A binding without, as on
// exFAT and FAT, can read the same after a write that puts its size and
// time back.
func BindingJournaled(b string) bool {
	return strings.HasPrefix(b, "posix:") || strings.Contains(b, ":usn:")
}

// recordFile is a record as stored, bound to the span size it was made with.
// Self is the hex SHA-256 of the record's encoding with Self empty; a record
// of recordVersion carries it, one of version 1 does not.
type recordFile struct {
	Version int   `json:"version"`
	Span    int64 `json:"span"`
	SpanRecord
	Self string `json:"self,omitempty"`
}

// recordVersion is the format Put writes. A reader of version 1 alone
// reads it as no record.
const recordVersion = 2

// selfDigest is the digest a record of recordVersion carries of itself.
func (rf recordFile) selfDigest() (string, error) {
	rf.Self = ""
	data, err := json.Marshal(rf)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// trusted reports whether a stored record may be used: one of
// recordVersion whose own digest holds, or one of version 1 that names a
// file, proven once by an earlier release. A version 1 record that names
// no file is read as none, and the file is met for the first time.
func (rf recordFile) trusted() bool {
	switch rf.Version {
	case 1:
		return rf.Self == "" && len(rf.Bindings) > 0
	case recordVersion:
		self, err := rf.selfDigest()
		return err == nil && rf.Self == self
	}
	return false
}

// chunkCount is the number of ChunkSize spans of an object of n bytes.
func chunkCount(n int64) int { return int((n + ChunkSize - 1) / ChunkSize) }

// maxRecordBytes bounds one record file: a 1 TB object has 65,536 spans.
const maxRecordBytes = 16 << 20

func (r SpanRecord) check() error {
	if _, err := checkDigest(r.Digest); err != nil {
		return err
	}
	if r.Length <= 0 || len(r.Spans) != chunkCount(r.Length) {
		return fmt.Errorf("modelfiles: record of %d bytes holds %d span digests", r.Length, len(r.Spans))
	}
	for i, s := range r.Spans {
		if _, err := checkDigest("sha256:" + s); err != nil {
			return fmt.Errorf("modelfiles: record span %d: %w", i, err)
		}
	}
	return nil
}

// SpanRecords is the folder in the provider host's private state that holds
// OA's span records, one file per object digest (INF-MS7). The folder is
// private to this account (privatedir); the account is the boundary, as for
// the section itself (INF-MS3).
type SpanRecords struct {
	dir string
	mu  sync.Mutex
}

// tempPrefix starts the name of a record Put is still writing.
const tempPrefix = ".record-"

// OpenSpanRecords opens, and creates when needed, the record folder dir,
// an absolute path in the provider host's private state, through the
// shared private-folder helper: it creates the folder private
// to this account and refuses one that is a file or a link, that another
// principal owns, or that is open beyond this account (and SYSTEM on
// Windows) (privatedir.ErrNotPrivate). It removes the partly written
// records a killed writer left, each older than staleTempAge.
func OpenSpanRecords(dir string) (*SpanRecords, error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("modelfiles: the span record folder must be an absolute path")
	}
	if err := privatedir.Ensure(dir); err != nil {
		return nil, fmt.Errorf("modelfiles: the span record folder: %w", err)
	}
	stale, err := filepath.Glob(filepath.Join(dir, tempPrefix+"*"))
	if err != nil {
		return nil, err
	}
	for _, p := range stale {
		// A writer in another process (the runtime's packer, a provider
		// host's fill) may be writing this file now: only one older than
		// staleTempAge is a killed writer's. One that cannot be removed
		// stays; nothing reads it.
		if info, err := os.Lstat(p); err == nil && time.Since(info.ModTime()) > staleTempAge {
			//unchecked: a partly written record that stays is never read
			os.Remove(p)
		}
	}
	return &SpanRecords{dir: filepath.Clean(dir)}, nil
}

// staleTempAge is how old a partly written record must be before opening
// its folder removes it: a writer finishes one in far less, so an older one
// is a killed writer's.
const staleTempAge = time.Hour

func (r *SpanRecords) path(digest string) (string, error) {
	hexed, err := checkDigest(digest)
	if err != nil {
		return "", err
	}
	return filepath.Join(r.dir, hexed+".json"), nil
}

// Lookup answers the record of the object digest names. A missing record,
// and one that does not parse, fails its own digest, names another digest,
// was made with another span size or holds the wrong number of spans, is
// answered as none: the next fill hashes the whole object again, and its
// proof writes the record anew. A record of version 1 is answered as it is
// when it names a file, and as none otherwise; it gains its own digest only
// when a proof writes it.
//
// Lookup takes no lock: each record is replaced whole, so a read finds the
// old record or the new one, also while a Put waits for a held file.
func (r *SpanRecords) Lookup(digest string) (SpanRecord, bool) {
	return r.lookup(digest)
}

func (r *SpanRecords) lookup(digest string) (SpanRecord, bool) {
	p, err := r.path(digest)
	if err != nil {
		return SpanRecord{}, false
	}
	// The record opens with delete sharing, so a writer's replace never
	// waits for this read; the read keeps the record it opened.
	f, err := recordfile.Open(p)
	if err != nil {
		return SpanRecord{}, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxRecordBytes+1))
	if err != nil || len(data) > maxRecordBytes {
		return SpanRecord{}, false
	}
	var rf recordFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&rf) != nil || !rf.trusted() || rf.Span != ChunkSize || rf.Digest != digest || rf.check() != nil {
		return SpanRecord{}, false
	}
	return rf.SpanRecord, true
}

// Put writes rec, replacing any record of the same digest. A record of the
// same spans keeps its bindings, except an older one of a file rec names
// again. Only OA's own hashing makes a record: a fill that hashed every
// byte, and a packer that hashed the object it packed.
//
// While another process holds the record's file, Put tries again until ctx
// ends; it then answers ctx's error with the refusal, which names the file,
// and removes its partly written copy. Puts of one store run one at a time,
// so a merge of bindings sees the record the previous Put wrote.
func (r *SpanRecords) Put(ctx context.Context, rec SpanRecord) error {
	if err := rec.check(); err != nil {
		return err
	}
	p, err := r.path(rec.Digest)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if old, ok := r.lookup(rec.Digest); ok && old.Length == rec.Length && slices.Equal(old.Spans, rec.Spans) {
		kept := slices.DeleteFunc(slices.Clone(old.Bindings), func(b string) bool {
			return slices.ContainsFunc(rec.Bindings, func(n string) bool { return bindingFile(n) == bindingFile(b) })
		})
		rec.Bindings = append(kept, rec.Bindings...)
	}
	rf := recordFile{Version: recordVersion, Span: ChunkSize, SpanRecord: rec}
	if rf.Self, err = rf.selfDigest(); err != nil {
		return err
	}
	data, err := json.Marshal(rf)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(r.dir, tempPrefix+"*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	err = errors.Join(err, tmp.Sync(), tmp.Close())
	if err == nil {
		err = recordfile.Replace(ctx, tmp.Name(), p)
	}
	if err != nil {
		//unchecked: removing a partly written record of this call; the write error is what the caller is told
		os.Remove(tmp.Name())
		return fmt.Errorf("modelfiles: writing the span record of %s: %w", rec.Digest, err)
	}
	return nil
}

// Decoder places an object's decoded bytes in view, all of it. spans are
// OA's record of the object when one exists, which it may check as it goes;
// they are nil on a first fill, when the fill hashes the whole object
// (INF-MS8). A decoder may leave bytes for the fill's hash pass to complete
// and return finish: the fill calls finish(i) once for each span i, on
// several goroutines at once, and hands the function it returns span i's
// bytes in order, one block at a time, each just before hashing it. That
// function completes the block in place and may complete later bytes of
// the same span; it writes no byte of another span. A nil finish, or a nil
// function for a span, leaves the bytes as decode wrote them.
type Decoder func(ctx context.Context, view []byte, spans []string) (finish func(span int) func(block []byte), err error)

// FedDecoder is a Decoder that also tells feed each span whose bytes it has
// placed for good.
type FedDecoder func(ctx context.Context, view []byte, spans []string, feed *SpanFeed) (finish func(span int) func(block []byte), err error)

// SpanFeed carries the spans of a fill whose bytes are final to the hash
// workers that check them. A nil feed takes nothing.
type SpanFeed struct {
	ready []chan struct{}
	once  []sync.Once
}

func newSpanFeed(n int) *SpanFeed {
	f := &SpanFeed{ready: make([]chan struct{}, n), once: make([]sync.Once, n)}
	for i := range f.ready {
		f.ready[i] = make(chan struct{})
	}
	return f
}

// Done says span's bytes are final. It may be called more than once.
func (f *SpanFeed) Done(span int) {
	if f == nil || span < 0 || span >= len(f.ready) {
		return
	}
	f.once[span].Do(func() { close(f.ready[span]) })
}

func (f *SpanFeed) all() {
	if f == nil {
		return
	}
	for i := range f.ready {
		f.Done(i)
	}
}
