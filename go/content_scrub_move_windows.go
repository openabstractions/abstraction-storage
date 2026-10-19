package storage

import (
	"context"
	"errors"
	"os"
	"unsafe"

	"github.com/openabstractions/abstraction-identity/fileid"
	"golang.org/x/sys/windows"
)

// moveNoReplace renames fromName in fromDir to toName in toDir through one
// handle on the source, opened beneath fromDir with no link followed and
// checked to be the file expect names. The rename never replaces a file at
// toName. exact reports that the moved file is the one expect names.
func moveNoReplace(ctx context.Context, fromDir *os.File, fromName string, toDir *os.File, toName string, expect fileid.FileID) (bool, error) {
	name, err := windows.NewNTUnicodeString(fromName)
	if err != nil {
		return false, err
	}
	attrs := windows.OBJECT_ATTRIBUTES{
		Length:        uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
		RootDirectory: windows.Handle(fromDir.Fd()), ObjectName: name, Attributes: windows.OBJ_CASE_INSENSITIVE,
	}
	var held windows.Handle
	var status windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&held, windows.DELETE|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		&attrs, &status, nil, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
		windows.FILE_NON_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	if err != nil {
		return false, removalNativeError(err)
	}
	file := os.NewFile(uintptr(held), fromName)
	defer file.Close()
	id, err := fileid.FromFile(ctx, file)
	if err != nil {
		return false, err
	}
	same := id.FileID().Equal(expect)
	//unchecked: an identity query duplicate
	id.Close()
	if !same {
		return false, ErrRemovalChanged
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// renameRemoval passes no replace flag: a file already at toName refuses
	// the rename.
	if err := renameRemoval(held, windows.Handle(toDir.Fd()), toName); err != nil {
		return false, errors.Join(errors.New("storage: quarantine move"), removalNativeError(err))
	}
	return true, nil
}
