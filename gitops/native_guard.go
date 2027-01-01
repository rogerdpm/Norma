package gitops

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// NativeGuardConfig is the filesystem policy applied to native Bash when git
// repositories are checked out for the run.
type NativeGuardConfig struct {
	ConfigPath string
	BinDir     string
	TmpDir     string
}

// EnableNativeToolGuard relocates each checkout's .git directory into the
// private run dir, installs a git wrapper that refuses mutating commands in
// read-only checkouts, and writes the Landlock/filesystem-guard config used by
// native Bash. Safe to call once after CheckoutAll.
func (m *RunManager) EnableNativeToolGuard() error {
	if m == nil {
		return fmt.Errorf("nil run manager")
	}
	if m.nativeGuardReady {
		return nil
	}
	gitDirsRoot := filepath.Join(m.privateDir, "gitdirs")
	if err := os.MkdirAll(gitDirsRoot, 0o700); err != nil {
		return err
	}
	for _, r := range m.repos {
		if r == nil {
			continue
		}
		if err := relocateGitDir(r, gitDirsRoot); err != nil {
			return fmt.Errorf("relocate git dir for %s: %w", r.Spec.FullName, err)
		}
	}

	binDir := filepath.Join(m.privateDir, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		return err
	}
	bashTmp := filepath.Join(m.privateDir, "bash-tmp")
	if err := os.MkdirAll(bashTmp, 0o700); err != nil {
		return err
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		return err
	}
	if err := writeGitWrapper(filepath.Join(binDir, "git"), realGit, m); err != nil {
		return err
	}

	writePaths := []string{bashTmp}
	for _, r := range m.repos {
		if r != nil && r.Spec.Access == "write" {
			writePaths = append(writePaths, r.Dir)
		}
	}
	entries, _ := os.ReadDir(m.runDir)
	ro := map[string]bool{}
	for _, d := range m.ReadOnlyDirs() {
		ro[strings.ToLower(d)] = true
	}
	writeCheckouts := map[string]bool{}
	for _, r := range m.repos {
		if r != nil && r.Spec.Access == "write" {
			writeCheckouts[strings.ToLower(r.Spec.CheckoutDir)] = true
		}
	}
	for _, e := range entries {
		name := e.Name()
		low := strings.ToLower(name)
		if ro[low] || writeCheckouts[low] || strings.EqualFold(name, ".git") {
			continue
		}
		writePaths = append(writePaths, filepath.Join(m.runDir, name))
	}

	var readOnlyPaths []string
	for _, r := range m.repos {
		if r == nil {
			continue
		}
		if r.GitDir != "" {
			readOnlyPaths = append(readOnlyPaths, r.GitDir)
		}
		readOnlyPaths = append(readOnlyPaths, filepath.Join(r.Dir, ".git"))
		if r.Spec.Access == "read" {
			readOnlyPaths = append(readOnlyPaths, r.Dir)
		}
	}
	mountedWritePaths := append([]string{m.runDir}, writePaths...)

	cfgPath := filepath.Join(m.privateDir, "fs-guard.json")
	payload, err := json.Marshal(struct {
		WritePaths        []string `json:"write_paths"`
		MountedWritePaths []string `json:"mounted_write_paths"`
		ReadOnlyPaths     []string `json:"read_only_paths"`
	}{WritePaths: writePaths, MountedWritePaths: mountedWritePaths, ReadOnlyPaths: readOnlyPaths})
	if err != nil {
		return err
	}
	if err := os.WriteFile(cfgPath, payload, 0o600); err != nil {
		return err
	}
	if err := writeMountGuard(filepath.Join(m.privateDir, "mount-guard.sh"), readOnlyPaths); err != nil {
		return err
	}
	m.nativeGuard = NativeGuardConfig{ConfigPath: cfgPath, BinDir: binDir, TmpDir: bashTmp}
	m.nativeGuardReady = true
	return nil
}

func writeMountGuard(path string, readOnlyPaths []string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("set -e\n")
	fmt.Fprintf(&b, "NORMA_EXE=%s\n", shellQuote(exe))
	b.WriteString("if [ \"$NORMA_GIT_FS_GUARD_STAGE\" != \"unshare\" ]; then\n")
	b.WriteString("  if command -v unshare >/dev/null 2>&1 && unshare --user --map-root-user --mount --propagation unchanged /bin/true >/dev/null 2>&1; then\n")
	b.WriteString("    NORMA_GIT_FS_GUARD_STAGE=unshare\n")
	b.WriteString("    export NORMA_GIT_FS_GUARD_STAGE\n")
	b.WriteString("    exec unshare --user --map-root-user --mount --propagation unchanged \"$0\" \"$@\"\n")
	b.WriteString("  fi\n")
	b.WriteString("  NORMA_GIT_FS_GUARD_STAGE=landlock\n")
	b.WriteString("  NORMA_GIT_FS_REMOUNT_OK=0\n")
	b.WriteString("  export NORMA_GIT_FS_GUARD_STAGE NORMA_GIT_FS_REMOUNT_OK\n")
	b.WriteString("  exec \"$NORMA_EXE\" --norma-git-fs-guard -- \"$@\"\n")
	b.WriteString("fi\n")
	b.WriteString("remount_ro() {\n")
	b.WriteString("  if [ -e \"$1\" ]; then\n")
	b.WriteString("    mount --bind \"$1\" \"$1\"\n")
	b.WriteString("    mount -o remount,ro,bind \"$1\"\n")
	b.WriteString("  fi\n")
	b.WriteString("}\n")
	for _, p := range readOnlyPaths {
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = p
		}
		fmt.Fprintf(&b, "remount_ro %s\n", shellQuote(abs))
	}
	b.WriteString("NORMA_GIT_FS_GUARD_STAGE=landlock\n")
	b.WriteString("NORMA_GIT_FS_REMOUNT_OK=1\n")
	b.WriteString("export NORMA_GIT_FS_GUARD_STAGE NORMA_GIT_FS_REMOUNT_OK\n")
	b.WriteString("exec \"$NORMA_EXE\" --norma-git-fs-guard -- \"$@\"\n")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o700) // #nosec G302 -- helper script must be executable by the owner
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// NativeGuard returns the native-tool guard paths after EnableNativeToolGuard.
func (m *RunManager) NativeGuard() NativeGuardConfig {
	if m == nil {
		return NativeGuardConfig{}
	}
	return m.nativeGuard
}

// GitDir returns the real git directory for a checkout_dir or full_name.
// After EnableNativeToolGuard this is the relocated private directory.
func (m *RunManager) GitDir(name string) string {
	r, err := m.ResolveRepo(name)
	if err != nil || r == nil {
		return ""
	}
	if r.GitDir != "" {
		return r.GitDir
	}
	return filepath.Join(r.Dir, ".git")
}

func relocateGitDir(r *CheckedOutRepo, gitDirsRoot string) error {
	src := filepath.Join(r.Dir, ".git")
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf(".git must not be a symlink")
	}
	dst := filepath.Join(gitDirsRoot, r.Spec.CheckoutDir)
	if info.IsDir() {
		if err := os.Rename(src, dst); err != nil {
			if copyErr := copyDir(src, dst); copyErr != nil {
				return copyErr
			}
			if rmErr := os.RemoveAll(src); rmErr != nil {
				return rmErr
			}
		}
	} else if r.GitDir != "" {
		dst = r.GitDir
	} else {
		return fmt.Errorf(".git is not a directory")
	}
	gitfile := "gitdir: " + dst + "\n"
	gitfilePath := filepath.Join(r.Dir, ".git")
	if err := os.WriteFile(gitfilePath, []byte(gitfile), 0o400); err != nil {
		return err
	}
	r.GitDir = dst
	return nil
}

func writeGitWrapper(path, realGit string, m *RunManager) error {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("set -e\n")
	fmt.Fprintf(&b, "REAL_GIT=%s\n", shellQuote(realGit))
	b.WriteString("cmd=\"\"\n")
	b.WriteString("cwd=\".\"\n")
	b.WriteString("dir=\".\"\n")
	b.WriteString("gitdir=\"\"\n")
	b.WriteString("worktree=\"\"\n")
	b.WriteString("skip=\"\"\n")
	b.WriteString("resolve_against() {\n")
	b.WriteString("  base=\"$1\"\n")
	b.WriteString("  path=\"$2\"\n")
	b.WriteString("  case \"$path\" in\n")
	b.WriteString("    /*) printf '%s' \"$path\" ;;\n")
	b.WriteString("    *) printf '%s/%s' \"$base\" \"$path\" ;;\n")
	b.WriteString("  esac\n")
	b.WriteString("}\n")
	b.WriteString("for arg in \"$@\"; do\n")
	b.WriteString("  if [ -n \"$skip\" ]; then\n")
	b.WriteString("    case \"$skip\" in\n")
	b.WriteString("      C) cwd=$(resolve_against \"$cwd\" \"$arg\"); dir=\"$cwd\" ;;\n")
	b.WriteString("      gitdir) gitdir=$(resolve_against \"$cwd\" \"$arg\") ;;\n")
	b.WriteString("      worktree) worktree=$(resolve_against \"$cwd\" \"$arg\") ;;\n")
	b.WriteString("    esac\n")
	b.WriteString("    skip=\"\"\n")
	b.WriteString("    continue\n")
	b.WriteString("  fi\n")
	b.WriteString("  case \"$arg\" in\n")
	b.WriteString("    -C) skip=C; continue ;;\n")
	b.WriteString("    -C?*) cwd=$(resolve_against \"$cwd\" \"${arg#-C}\"); dir=\"$cwd\"; continue ;;\n")
	b.WriteString("    -c|--config-env|--namespace|--super-prefix|--exec-path) skip=opt; continue ;;\n")
	b.WriteString("    --git-dir) skip=gitdir; continue ;;\n")
	b.WriteString("    --work-tree) skip=worktree; continue ;;\n")
	b.WriteString("    --git-dir=*) gitdir=$(resolve_against \"$cwd\" \"${arg#--git-dir=}\"); continue ;;\n")
	b.WriteString("    --work-tree=*) worktree=$(resolve_against \"$cwd\" \"${arg#--work-tree=}\"); continue ;;\n")
	b.WriteString("    -c*|--config-env=*|--namespace=*|--super-prefix=*|--exec-path=*) continue ;;\n")
	b.WriteString("    --) continue ;;\n")
	b.WriteString("    -*) continue ;;\n")
	b.WriteString("  esac\n")
	b.WriteString("  if [ -z \"$cmd\" ]; then cmd=\"$arg\"; fi\n")
	b.WriteString("done\n")
	b.WriteString("if [ -n \"$worktree\" ]; then dir=\"$worktree\"; else dir=\"$cwd\"; fi\n")
	b.WriteString("case \"$cmd\" in\n")
	b.WriteString("  commit|push|add|reset|checkout|switch|branch|rebase|merge|cherry-pick|revert|stash|am|tag|config|update-ref|symbolic-ref|gc|prune)\n")
	b.WriteString("    ;;\n")
	b.WriteString("  *) exec \"$REAL_GIT\" \"$@\" ;;\n")
	b.WriteString("esac\n")
	b.WriteString("absdir=$(CDPATH= cd -- \"$dir\" 2>/dev/null && pwd -P || printf '%s' \"$dir\")\n")
	b.WriteString("absgit=\"\"\n")
	b.WriteString("if [ -n \"$gitdir\" ]; then absgit=$(CDPATH= cd -- \"$gitdir\" 2>/dev/null && pwd -P || printf '%s' \"$gitdir\"); fi\n")
	for _, r := range m.repos {
		if r == nil {
			continue
		}
		msg := ReadOnlyRejectMessage(r.Spec.FullName)
		if r.Spec.Access == "read" {
			abs, err := filepath.Abs(r.Dir)
			if err != nil {
				abs = r.Dir
			}
			fmt.Fprintf(&b, "case \"$absdir\" in %s|%s/*)\n", shellQuote(abs), shellQuote(abs))
			fmt.Fprintf(&b, "  printf '%%s\\n' %s >&2\n", shellQuote(msg))
			b.WriteString("  exit 1\n")
			b.WriteString("  ;;\n")
			b.WriteString("esac\n")
		}
		if r.GitDir != "" {
			gitAbs, err := filepath.Abs(r.GitDir)
			if err != nil {
				gitAbs = r.GitDir
			}
			fmt.Fprintf(&b, "if [ -n \"$absgit\" ]; then case \"$absgit\" in %s|%s/*)\n", shellQuote(gitAbs), shellQuote(gitAbs))
			fmt.Fprintf(&b, "  printf '%%s\\n' %s >&2\n", shellQuote(msg))
			b.WriteString("  exit 1\n")
			b.WriteString("  ;;\n")
			b.WriteString("esac; fi\n")
		}
	}
	b.WriteString("exec \"$REAL_GIT\" \"$@\"\n")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o700) // #nosec G302 -- git wrapper must be executable by the owner
}

func copyDir(src, dst string) error {
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	srcRoot, err := os.OpenRoot(src)
	if err != nil {
		return err
	}
	defer func() { _ = srcRoot.Close() }()
	dstRoot, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer func() { _ = dstRoot.Close() }()
	return fs.WalkDir(srcRoot.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == "." {
			return nil
		}
		if d.IsDir() {
			return dstRoot.Mkdir(path, 0o700)
		}
		if d.Type()&fs.ModeSymlink != 0 {
			link, err := srcRoot.Readlink(path)
			if err != nil {
				return err
			}
			return dstRoot.Symlink(link, path)
		}
		data, err := srcRoot.ReadFile(path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return dstRoot.WriteFile(path, data, info.Mode().Perm())
	})
}
