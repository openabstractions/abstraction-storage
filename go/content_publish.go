package storage

import (
	"errors"
	"io/fs"
	"log"
	"os"
)

// linkPublish names from as to without replacing an existing to: a hard
// link, then the old name goes. A filesystem without hard links renames,
// which replaces a blob committed in the same instant with the same verified
// bytes. An existing to answers an error matching fs.ErrExist.
func linkPublish(from, to string) error {
	err := os.Link(from, to)
	if errors.Is(err, fs.ErrExist) {
		return err
	}
	if err != nil {
		_, statErr := os.Lstat(to)
		if statErr == nil {
			return &os.LinkError{Op: "publish", Old: from, New: to, Err: fs.ErrExist}
		}
		if !errors.Is(statErr, fs.ErrNotExist) {
			return errors.Join(err, statErr)
		}
		return os.Rename(from, to)
	}
	if err := os.Remove(from); err != nil && !errors.Is(err, fs.ErrNotExist) {
		// The blob is published and stays; the reservation's name shares its
		// bytes until recovery removes it.
		log.Printf("storage: the reservation %s stays beside its published blob: %v", from, err)
	}
	return nil
}
