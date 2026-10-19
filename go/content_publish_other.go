//go:build !windows && !linux && !darwin

package storage

// publishExclusive publishes through a hard link, which refuses an existing
// blob. An existing to answers an error matching fs.ErrExist.
func publishExclusive(from, to string) error { return linkPublish(from, to) }
