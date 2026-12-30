//go:build !windows

package tool

import (
	"os"
	"os/exec"

	"github.com/creack/pty"
)

// startPTY launches cmd attached to a new pseudo-terminal of the given size and
// returns the master file (read output / write input). Unix implementation via
// creack/pty. ptySupported reports platform support.
func clampUint16(v, def int) uint16 {
	if v <= 0 {
		v = def
	}
	if v > 65535 {
		v = 65535
	}
	return uint16(v)
}

func startPTY(cmd *exec.Cmd, rows, cols int) (*os.File, error) {
	return pty.StartWithSize(cmd, &pty.Winsize{Rows: clampUint16(rows, 24), Cols: clampUint16(cols, 80)})
}

func ptySupported() bool { return true }
