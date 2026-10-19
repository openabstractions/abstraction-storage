package layout

import (
	"path/filepath"
	"runtime"
	"strings"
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

// AccountRoamingAppData is AppData\Roaming under AccountHome on Windows: the
// RoamingAppData folder where Windows keeps it for an account that has not
// moved it. Other platforms have none.
func AccountRoamingAppData() (string, error) {
	if runtime.GOOS != "windows" {
		return "", refuse(UnsupportedPlatform, "", "a Windows roaming data folder requires Windows")
	}
	home, err := AccountHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "AppData", "Roaming"), nil
}

// ProgramFilesX86 is the ProgramFilesX86 known folder on Windows, which the
// machine's registry records and only an administrator changes. Other
// platforms have none.
func ProgramFilesX86() (string, error) {
	if runtime.GOOS != "windows" {
		return "", refuse(UnsupportedPlatform, "", "a ProgramFiles (x86) folder requires Windows")
	}
	dir, err := programFilesX86()
	if err != nil {
		return "", refuse(NoProfileFolder, "", "the ProgramFilesX86 known folder: %v", err)
	}
	if !filepath.IsAbs(dir) {
		return "", refuse(NoProfileFolder, dir, "the ProgramFilesX86 known folder is not absolute")
	}
	return filepath.Clean(dir), nil
}

// ProgramData is the machine's ProgramData folder on Windows as its registry
// records it: the profile list's ProgramData value, whose %SystemDrive% is
// the drive of the Windows folder the kernel reports. The ProgramData known
// folder expands %SystemDrive% from the starting program's environment, so
// it is not read. Other platforms have none.
func ProgramData() (string, error) {
	if runtime.GOOS != "windows" {
		return "", refuse(UnsupportedPlatform, "", "a ProgramData folder requires Windows")
	}
	dir, err := programData()
	if err != nil {
		return "", refuse(NoProfileFolder, "", "the recorded ProgramData folder: %v", err)
	}
	if !filepath.IsAbs(dir) {
		return "", refuse(NoProfileFolder, dir, "the recorded ProgramData folder is not absolute")
	}
	return filepath.Clean(dir), nil
}

// AccountSearchPath is the program search path Windows gives a new process
// of this account, as its registry records it: each folder of the machine's
// Path, then each of the account's. A variable in an entry is expanded from
// the recorded folders above and the Windows folder the kernel reports, then
// from the variables the account and the machine record; an entry naming a
// variable recorded nowhere, or one that is not absolute, is left out.
// Other platforms record none.
func AccountSearchPath() ([]string, error) {
	if runtime.GOOS != "windows" {
		return nil, refuse(UnsupportedPlatform, "", "a recorded program search path requires Windows")
	}
	entries, err := recordedPathEntries()
	if err != nil {
		return nil, refuse(NoProfileFolder, "", "the recorded program search path: %v", err)
	}
	var out []string
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		// A long-path spelling names the same folder.
		if rest, ok := strings.CutPrefix(entry, `\\?\`); ok && len(rest) > 2 && rest[1] == ':' {
			entry = rest
		}
		if entry == "" || strings.Contains(entry, "%") || !filepath.IsAbs(entry) {
			continue
		}
		out = append(out, filepath.Clean(entry))
	}
	return out, nil
}
