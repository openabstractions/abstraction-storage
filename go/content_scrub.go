package storage

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	hexcodec "encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/openabstractions/abstraction-identity/fileid"
)

// QuarantineFolder is the folder under the store root that holds blobs a scrub
// moved out of the committed namespace (STO-T9). Find never looks there.
const QuarantineFolder = "quarantine"

// ScrubOptions bound one scrub pass.
type ScrubOptions struct {
	// After resumes the walk after the blob whose hex digest it names, in
	// name order; "" starts at the first blob.
	After string
	// Budget is the bytes a pass hashes. The pass starts no blob once it has
	// hashed Budget bytes, and always hashes its first blob whole, so every
	// pass makes progress. Zero leaves the pass unbounded.
	Budget int64
	// Rate caps the bytes hashed per second, so a pass leaves the disk to
	// the readers it serves. Zero leaves it unthrottled.
	Rate int64
	// Now stamps quarantine names; nil uses time.Now.
	Now func() time.Time
	// Quarantined is called once for each blob a pass moves, after the move.
	Quarantined func(ScrubQuarantine)
}

// ScrubQuarantine is one blob a scrub moved out of the store.
type ScrubQuarantine struct {
	// Digest is the digest the blob's name claimed.
	Digest string
	// Actual is the digest its bytes hash to.
	Actual string
	// Moved is its name under QuarantineFolder.
	Moved string
	Size  int64
}

// ScrubReport counts one pass.
type ScrubReport struct {
	Checked     int
	Bytes       int64
	Quarantined int
	// Skipped counts names that are links or not regular files, and blobs
	// that changed or went while the pass hashed them.
	Skipped int
	// Next is the After of the next pass: "" when this pass reached the last
	// blob, otherwise the last blob it finished.
	Next string
}

// Scrub rehashes committed blobs in name order after opt.After and moves each
// one whose bytes do not hash to its name into QuarantineFolder, so a blob
// changed on disk stops being served under a digest it no longer has. A
// quarantined blob is moved, never deleted. Links and junctions are never
// followed: the blobs folder and each blob open with every link refused, and a
// name that is a link is skipped. A blob is moved only while its name still
// holds the exact file that was hashed, unchanged since, and the move never
// replaces a file (quarantine). A blob another program holds open without
// delete sharing stays, and the pass reports the error and goes on.
func (c *ContentStore) Scrub(ctx context.Context, opt ScrubOptions) (ScrubReport, error) {
	report := ScrubReport{Next: opt.After}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	blobs := filepath.Join(c.root, "blobs")
	dir, err := fileid.Open(ctx, fileid.Self, blobs, fileid.Options{Links: fileid.RefuseLinks, Read: true})
	if err != nil {
		return report, err
	}
	defer dir.Close()
	names, err := dir.File().Readdirnames(-1)
	if err != nil {
		return report, err
	}
	var keys []string
	for _, name := range names {
		key, ok := strings.CutPrefix(name, "sha256-")
		if ok && hexOf("sha256:"+key) == key && key > opt.After {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	pace := scrubPace{rate: opt.Rate, start: time.Now()}
	var problems []error
	for i, key := range keys {
		if opt.Budget > 0 && i > 0 && report.Bytes >= opt.Budget {
			return report, errors.Join(problems...)
		}
		outcome, n, err := c.scrubBlob(ctx, dir, key, &pace, opt)
		report.Bytes += n
		if ctx.Err() != nil {
			// The blob in progress is hashed again by the next pass.
			return report, errors.Join(append(problems, ctx.Err())...)
		}
		report.Next = key
		switch outcome {
		case scrubChecked:
			report.Checked++
		case scrubQuarantined:
			report.Checked++
			report.Quarantined++
		case scrubSkipped:
			report.Skipped++
		}
		if err != nil {
			problems = append(problems, fmt.Errorf("scrub sha256:%s: %w", key, err))
		}
	}
	report.Next = ""
	return report, errors.Join(problems...)
}

type scrubOutcome int

const (
	scrubSkipped scrubOutcome = iota
	scrubChecked
	scrubQuarantined
)

func (c *ContentStore) scrubBlob(ctx context.Context, dir fileid.Handle, key string, pace *scrubPace, opt ScrubOptions) (scrubOutcome, int64, error) {
	name := "sha256-" + key
	leaf, err := dir.Beneath(name, fileid.Options{Read: true})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fileid.ErrLink) {
			return scrubSkipped, 0, nil
		}
		return scrubSkipped, 0, err
	}
	defer leaf.Close()
	info, err := leaf.File().Stat()
	if err != nil {
		return scrubSkipped, 0, err
	}
	if !info.Mode().IsRegular() {
		return scrubSkipped, 0, nil
	}
	sum := sha256.New()
	n, err := pace.hash(ctx, sum, leaf.File())
	if err != nil {
		return scrubSkipped, n, err
	}
	actual := hexcodec.EncodeToString(sum.Sum(nil))
	if actual == key {
		return scrubChecked, n, nil
	}
	if n != info.Size() || !c.stillNamed(ctx, dir, name, leaf, info) {
		// The file changed while it was hashed; the next pass hashes the
		// new one.
		return scrubSkipped, n, nil
	}
	moved, err := c.quarantine(ctx, name, leaf, opt.Now())
	if err != nil {
		return scrubChecked, n, err
	}
	if opt.Quarantined != nil {
		opt.Quarantined(ScrubQuarantine{Digest: "sha256:" + key, Actual: "sha256:" + actual, Moved: moved, Size: info.Size()})
	}
	return scrubQuarantined, n, nil
}

// stillNamed reports whether the blobs folder is still the folder dir holds
// and name in it still holds the hashed file with its size and modification
// time unchanged.
func (c *ContentStore) stillNamed(ctx context.Context, dir fileid.Handle, name string, leaf fileid.Handle, before os.FileInfo) bool {
	current, err := fileid.Open(ctx, fileid.Self, filepath.Join(c.root, "blobs"), fileid.Options{Links: fileid.RefuseLinks})
	if err != nil {
		return false
	}
	defer current.Close()
	if !current.FileID().Equal(dir.FileID()) {
		return false
	}
	named, err := current.Beneath(name, fileid.Options{})
	if err != nil {
		return false
	}
	defer named.Close()
	after, err := named.File().Stat()
	return err == nil && named.FileID().Equal(leaf.FileID()) && after.Size() == before.Size() && after.ModTime().Equal(before.ModTime())
}

// quarantine moves the hashed blob into QuarantineFolder under a fresh name
// and returns that name. Both folders are opened with every link refused and
// the move is made relative to the held folders by a rename that never
// replaces a file. On Windows the rename goes through a handle on the hashed
// file itself. Elsewhere a rename names the file, so a file that took the
// name after the check is moved back when its name is still free and
// otherwise stays in quarantine; nothing is deleted or replaced either way.
func (c *ContentStore) quarantine(ctx context.Context, name string, leaf fileid.Handle, now time.Time) (string, error) {
	blobs, err := fileid.Open(ctx, fileid.Self, filepath.Join(c.root, "blobs"), fileid.Options{Links: fileid.RefuseLinks})
	if err != nil {
		return "", err
	}
	defer blobs.Close()
	folder := filepath.Join(c.root, QuarantineFolder)
	if err := os.Mkdir(folder, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	held, err := fileid.Open(ctx, fileid.Self, folder, fileid.Options{Links: fileid.RefuseLinks})
	if err != nil {
		return "", err
	}
	defer held.Close()
	if !held.FileID().IsDir() {
		return "", fmt.Errorf("storage: %s is not a folder", QuarantineFolder)
	}
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	moved := name + "." + now.UTC().Format("20060102T150405Z") + "." + hexcodec.EncodeToString(random[:])
	exact, err := moveNoReplace(ctx, blobs.File(), name, held.File(), moved, leaf.FileID())
	if err != nil {
		return "", err
	}
	//unchecked: the move is done; a folder flush that fails leaves it to the file system's own ordering
	_ = syncDir(filepath.Join(c.root, "blobs"))
	//unchecked: as above, for the quarantine folder
	_ = syncDir(folder)
	if exact {
		return moved, nil
	}
	landed, err := held.Beneath(moved, fileid.Options{})
	if err != nil {
		return "", fmt.Errorf("storage: %s moved to quarantine as %s and cannot be checked: %w", name, moved, err)
	}
	defer landed.Close()
	if landed.FileID().Equal(leaf.FileID()) {
		return moved, nil
	}
	if _, err := moveNoReplace(ctx, held.File(), moved, blobs.File(), name, landed.FileID()); err == nil {
		return "", fmt.Errorf("storage: %s changed while it moved; it was put back", name)
	}
	return "", fmt.Errorf("storage: %s changed while it moved; the moved file stays in quarantine as %s", name, moved)
}

// scrubPace hashes at no more than rate bytes a second over one pass.
type scrubPace struct {
	rate  int64
	start time.Time
	done  int64
}

const scrubChunk = 1 << 20

func (p *scrubPace) hash(ctx context.Context, sum io.Writer, f *os.File) (int64, error) {
	buffer := make([]byte, scrubChunk)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, err := f.Read(buffer)
		//unchecked: a hash.Hash write never fails
		_, _ = sum.Write(buffer[:n])
		total += int64(n)
		if waitErr := p.wait(ctx, int64(n)); waitErr != nil {
			return total, waitErr
		}
		if errors.Is(err, io.EOF) {
			return total, nil
		}
		if err != nil {
			return total, err
		}
	}
}

func (p *scrubPace) wait(ctx context.Context, n int64) error {
	p.done += n
	if p.rate <= 0 {
		return nil
	}
	due := p.start.Add(time.Duration(float64(p.done) / float64(p.rate) * float64(time.Second)))
	delay := time.Until(due)
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
