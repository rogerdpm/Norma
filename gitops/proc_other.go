//go:build !unix

package gitops

import (
	"os/exec"
	"time"
)

func setProcessGroup(_ *exec.Cmd) {}

func terminateProcessGroup(cmd *exec.Cmd, done <-chan error, _ time.Duration) error {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	return <-done
}
