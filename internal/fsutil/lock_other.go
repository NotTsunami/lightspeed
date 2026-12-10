//go:build !(windows || darwin || dragonfly || freebsd || linux || netbsd || openbsd)

package fsutil

import "os"

// No file locking on this platform: running two bots is not prevented.
func lockFile(*os.File) error { return nil }
func unlockFile(*os.File)     {}
