//go:build !windows

package layout

import (
	"errors"
	"os"
	"os/user"
	"strconv"
)

// accountHome reads the account database entry for the real user ID.
// user.LookupId answers from that entry alone; it never falls back to HOME.
func accountHome() (string, error) {
	u, err := user.LookupId(strconv.Itoa(os.Getuid()))
	if err != nil {
		return "", err
	}
	return u.HomeDir, nil
}

func programFiles() (string, error) {
	return "", errors.New("only Windows has a ProgramFiles folder")
}

func programFilesX86() (string, error) {
	return "", errors.New("only Windows has a ProgramFiles (x86) folder")
}

func programData() (string, error) {
	return "", errors.New("only Windows has a ProgramData folder")
}

func recordedPathEntries() ([]string, error) {
	return nil, errors.New("only Windows records a program search path")
}
