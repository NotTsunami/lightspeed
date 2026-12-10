// Package fsutil holds the two file operations the bot needs beyond the
// standard library: replacing a file atomically, and holding a lock file so
// only one bot runs against a database.
package fsutil

import (
	"errors"
	"os"
	"path/filepath"
)

// WriteFile replaces path with data by writing a temporary file next to it and
// renaming it into place, so a crash mid-write leaves the old contents rather
// than a truncated file.
func WriteFile(path string, data []byte, perm os.FileMode) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	// CreateTemp makes the file 0600; widen it only if asked to.
	if perm != 0o600 {
		if err = tmp.Chmod(perm); err != nil {
			return err
		}
	}
	if _, err = tmp.Write(data); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ErrLocked means another process holds the lock.
var ErrLocked = errors.New("already locked by another process")

// Lock takes an exclusive lock on path, creating the file if needed, and
// returns a function that releases it. The operating system drops the lock when
// the process exits, however it exits, so a crash never leaves a stale lock.
func Lock(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		unlockFile(f)
		f.Close()
	}, nil
}
