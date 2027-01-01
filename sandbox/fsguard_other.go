//go:build !linux

package sandbox

import "fmt"

func applyFSGuard(FSGuardConfig) error {
	// Landlock and the Linux mount helper are required to keep native Bash
	// from writing read-only checkouts. Refuse the command rather than
	// running the shell unguarded.
	return fmt.Errorf("native bash git guard requires Linux Landlock")
}

func dropFSGuardCaps() error { return nil }
