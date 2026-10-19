//go:build !windows && !linux && !darwin

package storage

// processBirth proves nothing here; a reservation's owner is judged by age.
func processBirth(int) (string, processState) { return "", processUnknown }

// machineID is unknown here; the host name alone names the machine.
func machineID() string { return "" }
