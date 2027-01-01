//go:build !linux

package sandbox

func applyFSGuard(FSGuardConfig) error {
	// Landlock is Linux-specific. Callers still install the git wrapper and
	// native file-tool policy; residual shell write risk is documented.
	return nil
}

func dropFSGuardCaps() error { return nil }
