//go:build linux

package runtime

import "golang.org/x/sys/unix"

// HardenProcessDumpable sets PR_SET_DUMPABLE=0 on Linux to restrict same-user
// access to /proc/<pid>/environ, /proc/<pid>/mem, and /proc/<pid>/fd (§5).
func HardenProcessDumpable() error {
	return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)
}
