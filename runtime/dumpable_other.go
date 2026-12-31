//go:build !linux

package runtime

// HardenProcessDumpable is a no-op on non-Linux platforms.
func HardenProcessDumpable() error { return nil }
