package storage

import (
	"crypto/sha256"
	hexenc "encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"runtime"
	"sync"
	"time"
)

// ownerSuffix names a reservation's owner record: <reservation>.owner.
const ownerSuffix = ".owner"

// ownerRecordLimit bounds the owner record a store reads back.
const ownerRecordLimit = 4 << 10

// unattendedLifetime is how long a reservation whose writer cannot be checked
// by process counts as live: one on another host, as on a NAS store, or one
// whose process this machine cannot read. It is judged stopped once neither
// the reservation nor its owner record changed for this long, which is longer
// than any OA writer's own upload lifetime (STO-W7's 30 idle seconds).
const unattendedLifetime = time.Hour

type processState int

const (
	processUnknown processState = iota
	processRunning
	processGone
)

// owner is the record beside a reservation naming the writer that owns it.
type owner struct {
	Host string `json:"host"`
	PID  int    `json:"pid"`
	// Birth is the process's creation time as this platform reports it, so
	// a reused PID never keeps a stopped writer's reservation alive.
	Birth string `json:"birth"`
	// Size is the size the writer declared; zero is unknown.
	Size int64 `json:"size"`
}

var (
	selfOnce  sync.Once
	selfOwner owner
)

// currentOwner is this process's owner record for a reservation of size.
func currentOwner(size int64) owner {
	selfOnce.Do(func() {
		host, _ := os.Hostname()
		if id := machineID(); host != "" && id != "" {
			// Two machines of one name on a shared store stay apart. The
			// machine id is confidential (machine-id(5)), so the record
			// carries an OpenAbstractions-specific hash of it.
			sum := sha256.Sum256([]byte("openabstractions storage reservation owner\x00" + id))
			host += "/" + hexenc.EncodeToString(sum[:16])
		}
		pid := os.Getpid()
		birth, _ := processBirth(pid)
		selfOwner = owner{Host: host, PID: pid, Birth: birth}
	})
	o := selfOwner
	o.Size = size
	return o
}

// writeOwner creates the owner record exclusively. A record that could not
// be written whole is removed.
func writeOwner(path string, o owner) error {
	data, err := json.Marshal(o)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return errors.Join(err, removeIfPresent(path))
	}
	return nil
}

// readOwner reads an owner record. A missing, oversized or malformed record
// answers an error, and its writer is then judged by age.
func readOwner(path string) (owner, error) {
	f, err := os.Open(path)
	if err != nil {
		return owner{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, ownerRecordLimit+1))
	if err != nil {
		return owner{}, err
	}
	if len(data) > ownerRecordLimit {
		return owner{}, errors.New("storage: owner record exceeds its limit")
	}
	var o owner
	if err := json.Unmarshal(data, &o); err != nil {
		return owner{}, err
	}
	return o, nil
}

// stopped reports whether the writer owning a reservation has stopped. On
// this host a writer is stopped when no process with its PID and creation
// time exists, and live while one does. A writer on another host, one whose
// record is missing or unreadable, and one whose process this machine cannot
// read are stopped once neither file changed for unattendedLifetime.
func stopped(reservation string, now time.Time) bool {
	ownerPath := reservation + ownerSuffix
	if o, err := readOwner(ownerPath); err == nil {
		self := currentOwner(0)
		if self.Host != "" && o.Host == self.Host && o.PID > 0 && o.Birth != "" {
			birth, state := processBirth(o.PID)
			switch {
			case state == processGone:
				return true
			case state == processRunning && birth != "":
				return birth != o.Birth
			}
		}
	}
	var latest time.Time
	seen := false
	for _, path := range []string{reservation, ownerPath} {
		info, err := os.Lstat(path)
		if err != nil {
			continue
		}
		seen = true
		if info.ModTime().After(latest) {
			latest = info.ModTime()
		}
	}
	return !seen || now.Sub(latest) > unattendedLifetime
}

// removeIfPresent removes path, clearing a read-only mark first on Windows.
// A file already gone is success.
func removeIfPresent(path string) error {
	if runtime.GOOS == "windows" {
		// Windows refuses to delete a read-only file. POSIX unlinks without
		// the file's write bit, so a name sharing a blob's inode never makes
		// the blob or its lent links writable.
		_ = clearReadOnly(path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
