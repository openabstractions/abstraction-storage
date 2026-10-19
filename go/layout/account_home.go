package layout

import (
	"path/filepath"
	"runtime"
)

// The program that starts a process sets its environment, so HOME,
// USERPROFILE, LOCALAPPDATA and ProgramFiles name the folders that program
// chose. AccountHome, AccountLocalAppData and ProgramFiles answer from what
// the operating system records instead. A security decision about where
// OpenAbstractions is installed, or which state folder is the installed
// runtime's, reads them.

// AccountHome is this account's home folder as the operating system records
// it: the profile folder (FOLDERID_Profile) on Windows, which the machine's
// profile list holds, and the home field of the account database entry for
// the process's real user ID elsewhere.
func AccountHome() (string, error) {
	home, err := accountHome()
	if err != nil {
		return "", refuse(NoProfileFolder, "", "the account's recorded home folder: %v", err)
	}
	if !filepath.IsAbs(home) {
		return "", refuse(NoProfileFolder, home, "the account's recorded home folder is not absolute")
	}
	return filepath.Clean(home), nil
}

// AccountLocalAppData is AppData\Local under AccountHome on Windows: the
// LocalAppData folder where Windows keeps it for an account that has not
// moved it. Other platforms have none.
func AccountLocalAppData() (string, error) {
	if runtime.GOOS != "windows" {
		return "", refuse(UnsupportedPlatform, "", "a Windows local data folder requires Windows")
	}
	home, err := AccountHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "AppData", "Local"), nil
}

// ProgramFiles is the ProgramFiles known folder on Windows, which the
// machine's registry records and only an administrator changes. Other
// platforms have none.
func ProgramFiles() (string, error) {
	if runtime.GOOS != "windows" {
		return "", refuse(UnsupportedPlatform, "", "a ProgramFiles folder requires Windows")
	}
	dir, err := programFiles()
	if err != nil {
		return "", refuse(NoProfileFolder, "", "the ProgramFiles known folder: %v", err)
	}
	if !filepath.IsAbs(dir) {
		return "", refuse(NoProfileFolder, dir, "the ProgramFiles known folder is not absolute")
	}
	return filepath.Clean(dir), nil
}
