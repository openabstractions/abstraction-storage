package storage

import (
	"errors"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// processBirth reads pid's start time in clock ticks since boot, prefixed by
// the boot's id, so a PID reused after a restart never matches. A PID
// without a /proc entry, or a zombie, is gone. Any other failure proves
// nothing.
func processBirth(pid int) (string, processState) {
	if pid <= 0 {
		return "", processUnknown
	}
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if errors.Is(err, os.ErrNotExist) {
		// A /proc mounted with hidepid hides live processes too; only the
		// kernel's no-such-process proves the writer gone.
		if errors.Is(unix.Kill(pid, 0), unix.ESRCH) {
			return "", processGone
		}
		return "", processUnknown
	}
	if err != nil {
		return "", processUnknown
	}
	// The command name may hold spaces and parentheses; the fields after
	// its last ')' start at field 3, the state, and field 22 is the start.
	end := strings.LastIndexByte(string(data), ')')
	if end < 0 {
		return "", processUnknown
	}
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) < 20 {
		return "", processUnknown
	}
	if fields[0] == "Z" || fields[0] == "X" {
		return "", processGone
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", processUnknown
	}
	return strings.TrimSpace(string(boot)) + ":" + fields[19], processRunning
}

// machineID is systemd's or D-Bus's machine id, empty when neither exists.
func machineID() string {
	for _, path := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
		if data, err := os.ReadFile(path); err == nil {
			if id := strings.TrimSpace(string(data)); id != "" {
				return id
			}
		}
	}
	return ""
}
