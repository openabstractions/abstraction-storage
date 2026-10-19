package storage

import (
	"errors"
	"strconv"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// processBirth reads pid's creation time, the 100 ns FILETIME as decimal.
// A PID that names no process, or names an exited one, is gone. Access denied
// and any other failure prove nothing.
func processBirth(pid int) (string, processState) {
	if pid <= 0 || uint64(pid) > uint64(^uint32(0)) {
		return "", processUnknown
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return "", processGone
		}
		return "", processUnknown
	}
	defer windows.CloseHandle(handle)
	const stillActive = 259
	var code uint32
	if windows.GetExitCodeProcess(handle, &code) != nil {
		return "", processUnknown
	}
	if code != stillActive {
		return "", processGone
	}
	var created, exited, kernel, user windows.Filetime
	if windows.GetProcessTimes(handle, &created, &exited, &kernel, &user) != nil {
		return "", processUnknown
	}
	return strconv.FormatUint(uint64(created.HighDateTime)<<32|uint64(created.LowDateTime), 10), processRunning
}

// machineID is the installation's MachineGuid, empty when it cannot be read.
func machineID() string {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Cryptography`, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return ""
	}
	defer key.Close()
	id, _, err := key.GetStringValue("MachineGuid")
	if err != nil {
		return ""
	}
	return id
}
