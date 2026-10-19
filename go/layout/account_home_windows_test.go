//go:build windows

package layout

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// TestRecordedFoldersIgnoreTheEnvironment: ProgramData, the roaming folder
// and the program search path come from what Windows records, whatever
// this process's environment names; a variable recorded nowhere leaves its
// entry out.
func TestRecordedFoldersIgnoreTheEnvironment(t *testing.T) {
	forged := t.TempDir()
	for _, name := range []string{"ProgramData", "ALLUSERSPROFILE", "SystemDrive", "SystemRoot", "USERPROFILE", "APPDATA", "LOCALAPPDATA"} {
		t.Setenv(name, forged)
	}
	windowsDir, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		t.Fatal(err)
	}
	data, err := ProgramData()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(filepath.VolumeName(data), filepath.VolumeName(windowsDir)) || strings.HasPrefix(strings.ToLower(data), strings.ToLower(forged)) {
		t.Fatalf("ProgramData %s under a forged environment", data)
	}
	home, err := AccountHome()
	if err != nil {
		t.Fatal(err)
	}
	if roaming, err := AccountRoamingAppData(); err != nil || roaming != filepath.Join(home, "AppData", "Roaming") {
		t.Fatalf("roaming %s %v", roaming, err)
	}
	search, err := AccountSearchPath()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range search {
		if !filepath.IsAbs(p) || strings.Contains(p, "%") || strings.HasPrefix(strings.ToLower(p), strings.ToLower(forged)) {
			t.Errorf("search path entry %q under a forged environment", p)
		}
	}
	if os.Getenv("PATH") != "" && len(search) == 0 {
		t.Error("the recorded search path is empty")
	}
}

func TestExpandRecorded(t *testing.T) {
	known := map[string]string{"systemroot": `C:\Windows`, "userprofile": `C:\Users\p`}
	for in, want := range map[string]string{
		`%SystemRoot%\system32`: `C:\Windows\system32`,
		`%USERPROFILE%\go\bin`:  `C:\Users\p\go\bin`,
		`C:\plain`:              `C:\plain`,
		`%Nowhere%\bin`:         "",
		`100%`:                  `100%`,
	} {
		got, ok := expandRecorded(in, known)
		if want == "" {
			if ok {
				t.Errorf("%s expanded to %s", in, got)
			}
			continue
		}
		if !ok || got != want {
			t.Errorf("%s: %s %v, want %s", in, got, ok, want)
		}
	}
}
