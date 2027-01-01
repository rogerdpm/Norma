package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/Autumn-27/norma/tool"
)

func init() {
	if len(os.Args) >= 2 && os.Args[1] == tool.GitFSGuardArg {
		os.Exit(RunFSGuard(os.Args[2:]))
	}
}

// FSGuardConfig is the on-disk policy consumed by the native-tool filesystem guard.
type FSGuardConfig struct {
	WritePaths        []string `json:"write_paths"`
	MountedWritePaths []string `json:"mounted_write_paths"`
	ReadOnlyPaths     []string `json:"read_only_paths"`
}

const (
	gitFSGuardStageEnv   = "NORMA_GIT_FS_GUARD_STAGE"
	gitFSGuardRemountEnv = "NORMA_GIT_FS_REMOUNT_OK"
)

// FSGuard describes the native-tool guard installed for a git-enabled run.
type FSGuard struct {
	ConfigPath string
	BinDir     string
	TmpDir     string
}

// NativeToolsForGitRun returns Norma's native tools wrapped with the same
// read-only checkout and .git write policy enforced by confined file tools,
// and with Bash routed through the filesystem guard.
func NativeToolsForGitRun(workDir string, policy FileWritePolicy, guard FSGuard) []tool.CoreTool {
	base := tool.DefaultTools()
	out := make([]tool.CoreTool, 0, len(base))
	for _, ct := range base {
		switch ct.Name() {
		case "Write", "Edit", "MultiEdit":
			out = append(out, guardedFileTool{CoreTool: ct, workDir: workDir, policy: policy})
		case "Bash":
			out = append(out, guardedBashTool{CoreTool: ct, guard: guard})
		default:
			out = append(out, ct)
		}
	}
	return out
}

type guardedFileTool struct {
	tool.CoreTool
	workDir string
	policy  FileWritePolicy
}

func (t guardedFileTool) Call(ctx context.Context, input json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
	var args struct {
		FilePath string `json:"file_path"`
	}
	_ = json.Unmarshal(input, &args)
	resolved, err := t.checkPath(args.FilePath, tc)
	if err != nil {
		return tool.Errorf("Error: " + err.Error()), nil
	}
	return t.CoreTool.Call(ctx, rewriteFilePath(input, resolved), tc)
}

func (t guardedFileTool) checkPath(filePath string, tc *tool.ToolContext) (string, error) {
	workDir := t.workDir
	if tc != nil && tc.WorkingDir != "" {
		workDir = tc.WorkingDir
	}
	if workDir == "" {
		return "", fmt.Errorf("working directory is required")
	}
	absWork, err := filepath.Abs(workDir)
	if err != nil {
		return "", err
	}
	resolved := filePath
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(absWork, resolved)
	}
	absPath, err := filepath.Abs(resolved)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(absWork, absPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes the workspace", filePath)
	}
	if err := t.policy.CheckWrite(filepath.ToSlash(rel)); err != nil {
		return "", err
	}
	resolvedWork, err := resolveWritePath(absWork)
	if err != nil {
		resolvedWork = absWork
	}
	resolvedTarget, err := resolveWritePath(absPath)
	if err != nil {
		return "", fmt.Errorf("path %q could not be resolved", filePath)
	}
	resolvedRel, err := filepath.Rel(resolvedWork, resolvedTarget)
	if err != nil || resolvedRel == ".." || strings.HasPrefix(resolvedRel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes the workspace", filePath)
	}
	if err := t.policy.CheckWrite(filepath.ToSlash(resolvedRel)); err != nil {
		return "", err
	}
	return resolvedTarget, nil
}

// resolveWritePath walks path component by component, following every symlink
// including dangling ones, and appends any missing suffix to the resolved prefix.
func resolveWritePath(path string) (string, error) {
	return resolveWritePathDepth(path, 0)
}

func resolveWritePathDepth(path string, depth int) (string, error) {
	if depth > 40 {
		return "", fmt.Errorf("too many symlink levels")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	vol := filepath.VolumeName(abs)
	rest := strings.TrimPrefix(abs, vol)
	sep := string(filepath.Separator)
	parts := strings.Split(strings.TrimPrefix(rest, sep), sep)
	current := vol + sep
	if current == "" {
		current = sep
	}
	for i, part := range parts {
		if part == "" || part == "." {
			continue
		}
		next := filepath.Join(current, part)
		info, err := os.Lstat(next)
		if err != nil {
			if os.IsNotExist(err) {
				return filepath.Join(append([]string{current}, parts[i:]...)...), nil
			}
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(next)
			if err != nil {
				return "", err
			}
			if !filepath.IsAbs(link) {
				link = filepath.Join(current, link)
			}
			if i+1 < len(parts) {
				link = filepath.Join(append([]string{link}, parts[i+1:]...)...)
			}
			return resolveWritePathDepth(link, depth+1)
		}
		current = next
	}
	return current, nil
}

func rewriteFilePath(input json.RawMessage, resolved string) json.RawMessage {
	var payload map[string]any
	if err := json.Unmarshal(input, &payload); err != nil {
		return input
	}
	payload["file_path"] = resolved
	out, err := json.Marshal(payload)
	if err != nil {
		return input
	}
	return out
}

type guardedBashTool struct {
	tool.CoreTool
	guard FSGuard
}

func (t guardedBashTool) Call(ctx context.Context, input json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
	var tc2 tool.ToolContext
	if tc != nil {
		tc2 = *tc
	}
	if t.guard.ConfigPath != "" {
		tc2.Env = append(append([]string(nil), tc2.Env...), tool.GitFSGuardEnv+"="+t.guard.ConfigPath)
	}
	if t.guard.BinDir != "" {
		pathVal := os.Getenv("PATH")
		tc2.Env = append(tc2.Env, "PATH="+t.guard.BinDir+string(os.PathListSeparator)+pathVal)
	}
	if t.guard.TmpDir != "" {
		tc2.Env = append(tc2.Env, "TMPDIR="+t.guard.TmpDir, "TMP="+t.guard.TmpDir, "TEMP="+t.guard.TmpDir)
	}
	return t.CoreTool.Call(ctx, input, &tc2)
}

// RunFSGuard applies the configured filesystem restrictions and execs the
// remaining arguments. It is invoked via hidden re-exec, not by users.
func RunFSGuard(args []string) int {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "fs guard: missing command")
		return 126
	}
	cfgPath := os.Getenv(tool.GitFSGuardEnv)
	if cfgPath == "" {
		fmt.Fprintln(os.Stderr, "fs guard: missing config")
		return 126
	}
	raw, err := os.ReadFile(cfgPath) // #nosec G304,G703 -- config path is set by the harness in NORMA_GIT_FS_GUARD_CONFIG
	if err != nil {
		fmt.Fprintf(os.Stderr, "fs guard: read config: %v\n", err)
		return 126
	}
	var cfg FSGuardConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		fmt.Fprintf(os.Stderr, "fs guard: parse config: %v\n", err)
		return 126
	}
	if runtime.GOOS == "linux" && os.Getenv(gitFSGuardStageEnv) != "landlock" {
		helper := filepath.Join(filepath.Dir(cfgPath), "mount-guard.sh")
		if st, err := os.Stat(helper); err == nil && !st.IsDir() { // #nosec G703 -- helper path is derived from the harness config file
			argv := append([]string{helper}, args...)
			// #nosec G204,G702 -- helper is the harness-written mount-guard.sh next to the guard config
			if err := syscall.Exec(helper, argv, os.Environ()); err != nil {
				fmt.Fprintf(os.Stderr, "fs guard: mount helper: %v\n", err)
				return 126
			}
		}
	}
	if os.Getenv(gitFSGuardRemountEnv) == "1" && len(cfg.MountedWritePaths) > 0 {
		cfg.WritePaths = cfg.MountedWritePaths
		if err := dropFSGuardCaps(); err != nil {
			fmt.Fprintf(os.Stderr, "fs guard: drop caps: %v\n", err)
			return 126
		}
	}
	if err := applyFSGuard(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "fs guard: %v\n", err)
		return 126
	}
	bin, err := exec.LookPath(args[0])
	if err != nil {
		bin = args[0]
	}
	// #nosec G204,G702 -- filesystem guard execs the original Bash argv after applying Landlock
	if err := syscall.Exec(bin, args, os.Environ()); err != nil {
		fmt.Fprintf(os.Stderr, "fs guard: exec: %v\n", err)
		return 126
	}
	return 0
}
