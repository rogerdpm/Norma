package gitops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	sigkillGrace          = 2 * time.Second
	defaultMaxStdoutBytes = 1 << 20  // 1 MiB cap for general git stdout
	defaultMaxStderrBytes = 64 << 10 // 64 KiB cap for git stderr before 2 KiB redaction truncation
)

// limitedBuffer captures at most maxBytes into an internal bytes.Buffer while
// draining any excess bytes so the child process never blocks on a full pipe.
type limitedBuffer struct {
	buf       bytes.Buffer
	maxBytes  int
	truncated bool
}

func newLimitedBuffer(maxBytes int) *limitedBuffer {
	if maxBytes <= 0 {
		maxBytes = defaultMaxStdoutBytes
	}
	return &limitedBuffer{maxBytes: maxBytes}
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if n == 0 {
		return 0, nil
	}
	rem := l.maxBytes - l.buf.Len()
	if rem > 0 {
		if n <= rem {
			_, _ = l.buf.Write(p)
			return n, nil
		}
		_, _ = l.buf.Write(p[:rem])
		l.truncated = true
		return n, nil
	}
	l.truncated = true
	return n, nil
}

func (l *limitedBuffer) String() string {
	return l.buf.String()
}

// trustedGitConfigFlags returns the security overrides prepended to every
// harness git command (§5).
func trustedGitConfigFlags() []string {
	return []string{
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "protocol.file.allow=never",
		"-c", "protocol.ext.allow=never",
		"-c", "http.followRedirects=false",
		"-c", "submodule.recurse=false",
		"-c", "commit.gpgsign=false",
		"-c", "tag.gpgsign=false",
	}
}

type gitExecSpec struct {
	Dir              string
	HomeDir          string
	Args             []string
	Timeout          time.Duration
	Network          bool
	CloneURL         string
	SessionToken     string
	CredentialHelper string
	KillCh           <-chan error // optional external abort (e.g. disk size limit)
	MaxStdoutBytes   int          // optional stdout capture limit; defaults to defaultMaxStdoutBytes
	MaxStderrBytes   int          // optional stderr capture limit; defaults to defaultMaxStderrBytes
	GitDir           string       // optional relocated git directory
	WorkTree         string       // optional work tree when GitDir is set
}

type gitExecResult struct {
	Stdout          string
	Stderr          string
	StdoutTruncated bool
	StderrTruncated bool
	ExitCode        int
	TimedOut        bool
	KilledBy        error
}

// CheckGitInstalled verifies that the git binary is on PATH.
func CheckGitInstalled() error {
	if _, err := exec.LookPath("git"); err != nil {
		return errors.New("git is not installed in the harness")
	}
	return nil
}

// ResolveCredentialHelper returns the credential helper command string passed
// to git's `-c credential.helper=<val>`.
func ResolveCredentialHelper(override string) (string, error) {
	if s := strings.TrimSpace(override); s != "" {
		return s, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("gitops: resolve norma executable: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	// Quote via sh-safe `!` invocation only if the path has whitespace; otherwise
	// git runs `<abs-path> git-credential-helper get` cleanly.
	if strings.ContainsAny(exe, " \t'\"") {
		return "!'" + strings.ReplaceAll(exe, "'", `'\''`) + "' git-credential-helper", nil
	}
	return exe + " git-credential-helper", nil
}

// runGit executes git without a shell using a strict allowlisted environment
// and process-group SIGTERM->SIGKILL cleanup.
func runGit(ctx context.Context, spec gitExecSpec) (gitExecResult, error) {
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fullArgs := append(trustedGitConfigFlags(), spec.Args...)

	env := allowlistedGitEnv(spec.HomeDir)
	if spec.GitDir != "" {
		env = append(env, "GIT_DIR="+spec.GitDir)
		workTree := spec.WorkTree
		if workTree == "" {
			workTree = spec.Dir
		}
		if workTree != "" {
			env = append(env, "GIT_WORK_TREE="+workTree)
		}
	}
	var tokenFile *os.File

	if spec.Network {
		u, err := url.Parse(spec.CloneURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return gitExecResult{}, errors.New("gitops: invalid clone_url for network operation")
		}
		helperCmd, err := ResolveCredentialHelper(spec.CredentialHelper)
		if err != nil {
			return gitExecResult{}, err
		}
		tf, err := CreateTokenFile(spec.SessionToken)
		if err != nil {
			return gitExecResult{}, fmt.Errorf("gitops: create token descriptor: %w", err)
		}
		tokenFile = tf
		defer func() { _ = tokenFile.Close() }()

		credArgs := []string{
			"-c", "credential.helper=",
			"-c", "credential.helper=" + helperCmd,
			"-c", "credential.useHttpPath=true",
		}
		// Prepend credential flags right after trusted config flags, before git subcommand.
		fullArgs = append(append(trustedGitConfigFlags(), credArgs...), spec.Args...)

		env = append(env,
			envTokenFD+"=3",
			envExpectedProtocol+"="+u.Scheme,
			envExpectedHost+"="+u.Host,
			envExpectedPath+"="+normalizeCredPath(u.Path),
		)
	}

	// #nosec G204 -- runGit executes the fixed "git" binary with explicit argv array (no shell).
	cmd := exec.Command("git", fullArgs...)
	if spec.Dir != "" {
		cmd.Dir = spec.Dir
	}
	cmd.Env = env
	setProcessGroup(cmd)
	if tokenFile != nil {
		cmd.ExtraFiles = []*os.File{tokenFile}
	}

	maxOut := spec.MaxStdoutBytes
	if maxOut <= 0 {
		maxOut = defaultMaxStdoutBytes
	}
	maxErr := spec.MaxStderrBytes
	if maxErr <= 0 {
		maxErr = defaultMaxStderrBytes
	}
	stdout := newLimitedBuffer(maxOut)
	stderr := newLimitedBuffer(maxErr)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return gitExecResult{}, err
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		return buildExecResult(stdout, stderr, err, false, nil), nil
	case killReason := <-spec.KillCh:
		err := terminateProcessGroup(cmd, done, sigkillGrace)
		return buildExecResult(stdout, stderr, err, false, killReason), nil
	case <-cctx.Done():
		err := terminateProcessGroup(cmd, done, sigkillGrace)
		timedOut := errors.Is(cctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		return buildExecResult(stdout, stderr, err, timedOut, cctx.Err()), nil
	}
}

func buildExecResult(stdout, stderr *limitedBuffer, waitErr error, timedOut bool, killedBy error) gitExecResult {
	res := gitExecResult{
		Stdout:          stdout.String(),
		Stderr:          stderr.String(),
		StdoutTruncated: stdout.truncated,
		StderrTruncated: stderr.truncated,
		TimedOut:        timedOut,
		KilledBy:        killedBy,
	}
	if waitErr == nil {
		res.ExitCode = 0
		return res
	}
	var ee *exec.ExitError
	if errors.As(waitErr, &ee) {
		res.ExitCode = ee.ExitCode()
		return res
	}
	res.ExitCode = -1
	return res
}

func allowlistedGitEnv(homeDir string) []string {
	pathVal := os.Getenv("PATH")
	if pathVal == "" && runtime.GOOS != "windows" {
		pathVal = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	return []string{
		"PATH=" + pathVal,
		"HOME=" + homeDir,
		"LANG=C.UTF-8",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_LFS_SKIP_SMUDGE=1",
	}
}

// ValidateBranchWithGit runs `git check-ref-format --branch` with the allowlisted env.
func ValidateBranchWithGit(ctx context.Context, homeDir, branch string) error {
	if strings.HasPrefix(branch, "-") || strings.TrimSpace(branch) == "" {
		return fmt.Errorf("invalid branch name %q", branch)
	}
	res, err := runGit(ctx, gitExecSpec{
		HomeDir: homeDir,
		Args:    []string{"check-ref-format", "--branch", branch},
		Timeout: 5 * time.Second,
	})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("invalid git branch name %q", branch)
	}
	return nil
}

// dirSizeBytes measures the total size of regular files under dir without following symlinks.
func dirSizeBytes(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d == nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if !d.IsDir() {
			if info, ierr := d.Info(); ierr == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

// verifyRealCheckoutDir confirms checkoutDir is a real directory inside runDir
// and that .git is either a real directory or a gitfile pointing at gitDir.
func verifyRealCheckoutDir(runDir, checkoutDir, gitDir string) error {
	absRun, err := filepath.EvalSymlinks(runDir)
	if err != nil {
		return fmt.Errorf("verify run directory: %w", err)
	}
	info, err := os.Lstat(checkoutDir)
	if err != nil {
		return fmt.Errorf("checkout directory missing: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("checkout directory must be a real directory, not a symlink")
	}
	resolved, err := filepath.EvalSymlinks(checkoutDir)
	if err != nil {
		return fmt.Errorf("resolve checkout directory: %w", err)
	}
	rel, err := filepath.Rel(absRun, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return errors.New("checkout directory escapes run directory")
	}
	dotGit := filepath.Join(resolved, ".git")
	ginfo, err := os.Lstat(dotGit)
	if err != nil {
		return fmt.Errorf(".git directory missing: %w", err)
	}
	if ginfo.Mode()&os.ModeSymlink != 0 {
		return errors.New(".git must not be a symlink")
	}
	if ginfo.IsDir() {
		if gitDir != "" {
			resolvedGit, err := filepath.EvalSymlinks(dotGit)
			if err != nil {
				return err
			}
			want, err := filepath.EvalSymlinks(gitDir)
			if err != nil {
				want = gitDir
			}
			if resolvedGit != want {
				return errors.New(".git directory does not match relocated git dir")
			}
		}
		return nil
	}
	if gitDir == "" {
		return errors.New(".git must be a real directory, not a symlink")
	}
	data, err := os.ReadFile(dotGit)
	if err != nil {
		return fmt.Errorf("read .git gitfile: %w", err)
	}
	line := strings.TrimSpace(string(data))
	const prefix = "gitdir:"
	if !strings.HasPrefix(strings.ToLower(line), prefix) {
		return errors.New(".git gitfile is invalid")
	}
	target := strings.TrimSpace(line[len(prefix):])
	if target == "" {
		return errors.New(".git gitfile is invalid")
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(resolved, target)
	}
	got, err := filepath.EvalSymlinks(target)
	if err != nil {
		return fmt.Errorf("resolve gitdir: %w", err)
	}
	want, err := filepath.EvalSymlinks(gitDir)
	if err != nil {
		want = gitDir
	}
	if got != want {
		return errors.New(".git gitfile does not match relocated git dir")
	}
	gdirInfo, err := os.Lstat(gitDir)
	if err != nil || !gdirInfo.IsDir() || gdirInfo.Mode()&os.ModeSymlink != 0 {
		return errors.New("relocated git dir must be a real directory")
	}
	return nil
}
