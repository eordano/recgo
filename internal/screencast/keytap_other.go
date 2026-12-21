//go:build !linux

package screencast

// StartKeyTap is Linux-only so far; elsewhere it returns ErrNoKeyTap.
func StartKeyTap(onKey func()) (func(), error) { return nil, ErrNoKeyTap }
