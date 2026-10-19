//go:build windows

package layout

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/openabstractions/abstraction-identity/fileid"
	"golang.org/x/sys/windows"
)

// [STO-L9] A root reached through a junction is refused. mklink /J needs no
// privilege, so the junction is real.
func TestEnsureRefusesAJunction(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "elsewhere")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "S")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v: %s", err, out)
	}
	if reason := ReasonOf(Ensure(link, link)); reason != Link {
		t.Fatalf("reason %q, want %q", reason, Link)
	}
	if err := CheckPrivateStatePath(context.Background(), link, []string{target}); err == nil {
		t.Fatal("linked account-state alias admitted")
	}
	f := openInspectionFixture(t, link, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS)
	e, err := InspectHandle(f)
	if err != nil || e.Path != link || !e.Exists || !e.Link || !e.Dir || e.Private {
		t.Fatalf("held junction entry %+v, %v", e, err)
	}
}

func openInspectionFixture(t *testing.T, path string, flags uint32) *os.File {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(h), path)
	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	})
	return f
}

func TestInspectHandleUsesTheOriginalWindowsEntry(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	me := user.User.Sid.String()
	owner := "D:P(A;;FA;;;" + me + ")"
	dir := t.TempDir()
	path := filepath.Join(dir, "journal.json")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// The owner can inspect the ACL without opening the journal's data.
	setDACL(t, path, "D:P(D;;0x1;;;"+me+")(A;;FA;;;"+me+")(A;;FR;;;BU)")
	if _, err := os.ReadFile(path); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("fixture did not deny data access: %v", err)
	}
	parent, err := fileid.Open(t.Context(), fileid.Self, dir, fileid.Options{Links: fileid.RefuseLinks})
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	retained, err := parent.Beneath(filepath.Base(path), fileid.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer retained.Close()
	f := retained.File()
	original := checkInspectionParity(t, f)
	if !hasOther(original.Readers) || hasOther(original.Writers) {
		t.Fatalf("read-only group entry %+v", original)
	}
	if err := os.Rename(path, filepath.Join(dir, "retained.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	setDACL(t, path, owner+"(A;;0x2;;;BU)")
	replacement := checkInspectionParity(t, openInspectionFixture(t, path, 0))
	if !hasOther(replacement.Writers) {
		t.Fatalf("replacement with a group writer %+v", replacement)
	}
	held, err := InspectHandle(f)
	if err != nil || !reflect.DeepEqual(held, original) {
		t.Fatalf("after renaming, held entry %+v, %v, want %+v", held, err, original)
	}
}

// [STO-L9] A root Everyone may read is tightened to a private folder of this
// account and SYSTEM (identity ID-D1); one Everyone may write is refused.
func TestEnsureTightensAndRefusesByTheDACL(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	me := user.User.Sid.String()
	for _, c := range []struct {
		name, everyone string
		want           Reason
	}{
		{"read", "FR", ""},
		{"write", "FA", OpenToOthers},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "S")
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatal(err)
			}
			setDACL(t, root, "D:P(A;OICI;FA;;;"+me+")(A;OICI;"+c.everyone+";;;WD)")
			err := Ensure(root, root)
			if reason := ReasonOf(err); reason != c.want {
				t.Fatalf("reason %q, want %q (%v)", reason, c.want, err)
			}
			if c.want != "" {
				return
			}
			e, err := inspect(root, false)
			if err != nil {
				t.Fatal(err)
			}
			if len(e.Readers) != 0 {
				t.Fatalf("after tightening others still read: %+v", e)
			}
		})
	}
}

// [STO-L9] A folder whose DACL grants OWNER RIGHTS, as Python's owner-only
// mkdir writes it, is this account's own: OWNER RIGHTS writes as the owner.
func TestEnsureReadsOwnerRightsAsTheOwner(t *testing.T) {
	root := filepath.Join(t.TempDir(), "S")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	setDACL(t, root, "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;OW)")
	if err := Ensure(root, root); err != nil {
		t.Fatalf("an owner-rights folder of this account is refused: %v", err)
	}
	e, err := inspect(root, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range e.Writers {
		if w == Other {
			t.Fatalf("OWNER RIGHTS read as another account: %+v", e)
		}
	}
}

// notYetPrivate gives p, a folder this test made, the protected DACL layout
// wrote before it took identity ID-D1's: this account, SYSTEM and
// Administrators.
func notYetPrivate(t *testing.T, p string) {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	me := user.User.Sid.String()
	setDACL(t, p, "D:P(A;OICI;FA;;;"+me+")(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)")
}

func setDACL(t *testing.T, p, sddl string) {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(p, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
}

// [STO-L4] On Windows an ordinary account may add new entries to a machine
// folder that inherits %ProgramData%'s DACL; the folder still passes, since
// every file read is checked itself, while a folder Everyone may delete from
// does not. Both folders are this test's own, so ownership is judged apart.
func TestMachineFolderAddRightsAreNotWrites(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	me := user.User.Sid.String()
	add := filepath.Join(t.TempDir(), "add")
	del := filepath.Join(t.TempDir(), "delete")
	for _, d := range []string{add, del} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Users may add files and subfolders (0x6), as %ProgramData% grants.
	setDACL(t, add, "D:P(A;;FA;;;"+me+")(A;;0x6;;;BU)")
	// Everyone may delete what the folder holds (FILE_DELETE_CHILD, 0x40).
	setDACL(t, del, "D:P(A;;FA;;;"+me+")(A;;0x40;;;WD)")
	e, err := inspect(add, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range e.Writers {
		if w == Other {
			t.Fatalf("adding entries counted as writing a machine folder: %+v", e)
		}
	}
	e, err = inspect(del, true)
	if err != nil {
		t.Fatal(err)
	}
	if !hasOther(e.Writers) {
		t.Fatalf("deleting entries did not count as writing a machine folder: %+v", e)
	}
	if e, err = inspect(add, false); err != nil || !hasOther(e.Writers) {
		t.Fatalf("adding entries to a user root did not count as writing it: %+v %v", e, err)
	}
}
