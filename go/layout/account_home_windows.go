//go:build windows

package layout

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func accountHome() (string, error) {
	return windows.KnownFolderPath(windows.FOLDERID_Profile, windows.KF_FLAG_DEFAULT)
}

func programFiles() (string, error) {
	return windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, windows.KF_FLAG_DEFAULT)
}

func programFilesX86() (string, error) {
	return windows.KnownFolderPath(windows.FOLDERID_ProgramFilesX86, windows.KF_FLAG_DEFAULT)
}

// profileList is where the machine records its profile folders.
const profileList = `SOFTWARE\Microsoft\Windows NT\CurrentVersion\ProfileList`

func programData() (string, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, profileList, registry.QUERY_VALUE)
	if err != nil {
		return "", err
	}
	defer k.Close()
	raw, _, err := k.GetStringValue("ProgramData")
	if err != nil {
		return "", err
	}
	windowsDir, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		return "", err
	}
	dir, ok := expandRecorded(raw, map[string]string{"systemdrive": filepath.VolumeName(windowsDir), "systemroot": windowsDir})
	if !ok {
		return "", fmt.Errorf("the profile list's ProgramData value %q names a variable the machine does not record", raw)
	}
	return dir, nil
}

// The keys that hold the machine's and the account's recorded variables.
const (
	machineEnvironment = `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`
	accountEnvironment = `Environment`
)

// recordedPathEntries are the machine's Path entries, then the account's,
// with every variable expanded from recorded values; an entry whose
// variable is recorded nowhere stays unexpanded.
func recordedPathEntries() ([]string, error) {
	known, err := recordedVariables()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, key := range []struct {
		root registry.Key
		path string
	}{{registry.LOCAL_MACHINE, machineEnvironment}, {registry.CURRENT_USER, accountEnvironment}} {
		raw, err := readValue(key.root, key.path, "Path")
		if err != nil {
			return nil, err
		}
		for _, entry := range strings.Split(raw, ";") {
			expanded, _ := expandRecorded(entry, known)
			out = append(out, expanded)
		}
	}
	return out, nil
}

// recordedVariables maps lower-case variable names to the folders the
// operating system records for them, then to the account's and the
// machine's recorded variables, each expanded once from the folders.
func recordedVariables() (map[string]string, error) {
	windowsDir, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		return nil, err
	}
	home, err := AccountHome()
	if err != nil {
		return nil, err
	}
	known := map[string]string{
		"systemroot": windowsDir, "windir": windowsDir, "systemdrive": filepath.VolumeName(windowsDir),
		"userprofile": home, "homedrive": filepath.VolumeName(home), "homepath": strings.TrimPrefix(home, filepath.VolumeName(home)),
		"localappdata": filepath.Join(home, "AppData", "Local"), "appdata": filepath.Join(home, "AppData", "Roaming"),
	}
	if dir, err := ProgramFiles(); err == nil {
		known["programfiles"], known["programw6432"] = dir, dir
		known["commonprogramfiles"], known["commonprogramw6432"] = filepath.Join(dir, "Common Files"), filepath.Join(dir, "Common Files")
	}
	if dir, err := ProgramFilesX86(); err == nil {
		known["programfiles(x86)"], known["commonprogramfiles(x86)"] = dir, filepath.Join(dir, "Common Files")
	}
	if dir, err := ProgramData(); err == nil {
		known["programdata"], known["allusersprofile"] = dir, dir
	}
	base := make(map[string]string, len(known))
	for name, value := range known {
		base[name] = value
	}
	// The account's variables take precedence over the machine's, as
	// Windows builds a new process's environment.
	for _, key := range []struct {
		root registry.Key
		path string
	}{{registry.CURRENT_USER, accountEnvironment}, {registry.LOCAL_MACHINE, machineEnvironment}} {
		k, err := registry.OpenKey(key.root, key.path, registry.QUERY_VALUE)
		if errors.Is(err, registry.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		names, err := k.ReadValueNames(-1)
		if err != nil {
			k.Close()
			return nil, err
		}
		for _, name := range names {
			lower := strings.ToLower(name)
			if _, set := known[lower]; set || lower == "path" {
				continue
			}
			raw, _, err := k.GetStringValue(name)
			if err != nil {
				continue
			}
			if value, ok := expandRecorded(raw, base); ok {
				known[lower] = value
			}
		}
		k.Close()
	}
	return known, nil
}

// readValue is one string value; an absent key or value reads empty.
func readValue(root registry.Key, path, name string) (string, error) {
	k, err := registry.OpenKey(root, path, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer k.Close()
	v, _, err := k.GetStringValue(name)
	if errors.Is(err, registry.ErrNotExist) {
		return "", nil
	}
	return v, err
}

// expandRecorded replaces each %name% in s from known, matched without
// case as Windows matches variable names. It reports false, with the
// variable left in place, when known lacks a name.
func expandRecorded(s string, known map[string]string) (string, bool) {
	var out strings.Builder
	ok := true
	for {
		start := strings.IndexByte(s, '%')
		if start < 0 {
			out.WriteString(s)
			return out.String(), ok
		}
		end := strings.IndexByte(s[start+1:], '%')
		if end < 0 {
			out.WriteString(s)
			return out.String(), ok
		}
		name := s[start+1 : start+1+end]
		out.WriteString(s[:start])
		if value, found := known[strings.ToLower(name)]; found && name != "" {
			out.WriteString(value)
		} else {
			ok = false
			out.WriteString(s[start : start+end+2])
		}
		s = s[start+end+2:]
	}
}
