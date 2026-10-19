package storage

import (
	"strconv"

	"golang.org/x/sys/unix"
)

// darwinZombie is p_stat's SZOMB (sys/proc.h): exited, not yet reaped.
const darwinZombie = 5

// processBirth reads pid's kernel p_starttime through kern.proc.pid. A PID
// that names no process, or a zombie, is gone. A failed read proves nothing.
func processBirth(pid int) (string, processState) {
	if pid <= 0 || pid > 1<<31-1 {
		return "", processUnknown
	}
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if err != nil {
		return "", processUnknown
	}
	if len(procs) == 0 {
		return "", processGone
	}
	p := procs[0].Proc
	if p.P_pid != int32(pid) {
		return "", processUnknown
	}
	if p.P_stat == darwinZombie {
		return "", processGone
	}
	tv := p.P_starttime
	return strconv.FormatInt(int64(tv.Sec), 10) + "." + strconv.FormatInt(int64(tv.Usec), 10), processRunning
}

// machineID is unread here; the host name alone names the machine.
func machineID() string { return "" }
