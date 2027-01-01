package tool

import (
	"os"
	"os/exec"
	"strings"
)

// GitFSGuardArg is the hidden re-exec flag used to apply a git workspace
// filesystem guard before replacing the process with the real shell.
const GitFSGuardArg = "--norma-git-fs-guard"

// GitFSGuardEnv names the config file consumed by the filesystem guard.
const GitFSGuardEnv = "NORMA_GIT_FS_GUARD_CONFIG"

func gitFSGuardConfig(env []string) string {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == GitFSGuardEnv {
			return v
		}
	}
	return ""
}

// applyGitFSGuard rewrites cmd so the current binary re-execs into the
// filesystem guard, which then execs the original shell command.
func applyGitFSGuard(cmd *exec.Cmd, env []string) {
	if cmd == nil || gitFSGuardConfig(env) == "" {
		return
	}
	exe, err := os.Executable()
	if err != nil || exe == "" {
		// The git filesystem guard is required. Do not fall back to an unguarded shell.
		cmd.Path = ""
		cmd.Args = nil
		return
	}
	origPath := cmd.Path
	origArgs := append([]string(nil), cmd.Args...)
	if origPath == "" && len(origArgs) > 0 {
		origPath = origArgs[0]
	}
	if origPath == "" {
		cmd.Path = ""
		cmd.Args = nil
		return
	}
	if len(origArgs) == 0 {
		origArgs = []string{origPath}
	} else {
		origArgs[0] = origPath
	}
	cmd.Path = exe
	cmd.Args = append([]string{exe, GitFSGuardArg, "--"}, origArgs...)
}
