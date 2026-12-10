//go:build !windows

package auth

// protectionAvailable is false here: the token cache is plaintext JSON (mode
// 0600).
const protectionAvailable = false

// protect and unprotect pass data through unchanged.
func protect(data []byte) ([]byte, error)   { return data, nil }
func unprotect(blob []byte) ([]byte, error) { return blob, nil }
