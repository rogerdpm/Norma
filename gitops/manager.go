package gitops

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/norma/contracts"
	"github.com/Autumn-27/norma/observability"
)

const (
	maxStderrEventBytes = 2048
	bytesPerMiB         = 1024 * 1024
)

// Options tunes checkout concurrency, timeouts, disk caps, and helper path.
type Options struct {
	CloneDepth          int
	CloneDepthSet       bool
	CloneConcurrency    int
	CloneTimeout        time.Duration
	CheckoutTimeout     time.Duration
	MaxRepoMB           int64
	MaxTotalMB          int64
	DiskPollInterval    time.Duration
	CredentialHelperCmd string
}

// DefaultOptions returns contract v1 default limits (§4.3).
func DefaultOptions() Options {
	return Options{
		CloneDepth:       50,
		CloneDepthSet:    true,
		CloneConcurrency: 3,
		CloneTimeout:     60 * time.Second,
		CheckoutTimeout:  90 * time.Second,
		MaxRepoMB:        500,
		MaxTotalMB:       1024,
		DiskPollInterval: 500 * time.Millisecond,
	}
}

func (o Options) withDefaults() Options {
	def := DefaultOptions()
	if !o.CloneDepthSet && o.CloneDepth == 0 {
		o.CloneDepth = def.CloneDepth
	}
	if o.CloneDepth < 0 {
		o.CloneDepth = def.CloneDepth
	}
	if o.CloneConcurrency <= 0 {
		o.CloneConcurrency = def.CloneConcurrency
	}
	if o.CloneTimeout <= 0 {
		o.CloneTimeout = def.CloneTimeout
	}
	if o.CheckoutTimeout <= 0 {
		o.CheckoutTimeout = def.CheckoutTimeout
	}
	if o.MaxRepoMB <= 0 {
		o.MaxRepoMB = def.MaxRepoMB
	}
	if o.MaxTotalMB <= 0 {
		o.MaxTotalMB = def.MaxTotalMB
	}
	if o.DiskPollInterval <= 0 {
		o.DiskPollInterval = def.DiskPollInterval
	}
	return o
}

// CheckoutError represents a structured git_checkout_failed failure.
type CheckoutError struct {
	Message string
}

func (e *CheckoutError) Error() string { return e.Message }

// CheckedOutRepo tracks one repository checked out for the current run.
type CheckedOutRepo struct {
	Spec         contracts.SFGitRepository
	Identity     contracts.SFGitIdentity
	EffectiveRef string
	Dir          string
	GitDir       string
	InitialSHA   string
	mu           sync.Mutex
}

// RunManager owns per-run repository checkouts, private temp dirs, locks, and cleanup.
type RunManager struct {
	runDir           string
	privateDir       string
	homeDir          string
	hooksRoot        string
	sessionToken     string
	opts             Options
	repos            []*CheckedOutRepo
	byDir            map[string]*CheckedOutRepo
	byFullName       map[string]*CheckedOutRepo
	hasWrite         bool
	runCancel        context.CancelFunc
	cleanupOnce      sync.Once
	nativeGuard      NativeGuardConfig
	nativeGuardReady bool
}

// EventEmitter receives normalized git_checkout tool start/end events.
type EventEmitter func(contracts.HarnessEvent)

// CheckoutAll validates git availability, prepares private temp dirs, clones
// every repository in gitCfg concurrently (bounded by CloneConcurrency), configures
// local identity and read-only enforcement, and returns a ready RunManager.
// If any repository fails, sibling clones are cancelled and all directories are cleaned up.
func CheckoutAll(
	ctx context.Context,
	runDir string,
	gitCfg *contracts.SFGitConfig,
	sessionToken string,
	opts Options,
	emit EventEmitter,
) (*RunManager, error) {
	opts = opts.withDefaults()
	var privateDir string
	success := false
	defer func() {
		if !success {
			if privateDir != "" {
				_ = os.RemoveAll(privateDir)
			}
			if runDir != "" {
				_ = os.RemoveAll(runDir)
			}
		}
	}()

	if err := CheckGitInstalled(); err != nil {
		return nil, &CheckoutError{Message: "git_checkout_failed: " + err.Error()}
	}
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return nil, &CheckoutError{Message: fmt.Sprintf("git_checkout_failed: prepare run directory: %v", err)}
	}
	_ = os.Chmod(runDir, 0o700) // #nosec G302 -- directory requires owner execute bit for traversal

	var err error
	privateDir, err = os.MkdirTemp("", "norma-git-run-*")
	if err != nil {
		return nil, &CheckoutError{Message: fmt.Sprintf("git_checkout_failed: create private temp dir: %v", err)}
	}
	_ = os.Chmod(privateDir, 0o700) // #nosec G302 -- directory requires owner execute bit for traversal
	homeDir := filepath.Join(privateDir, "home")
	hooksRoot := filepath.Join(privateDir, "hooks")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		return nil, &CheckoutError{Message: fmt.Sprintf("git_checkout_failed: create private home dir: %v", err)}
	}
	if err := os.MkdirAll(hooksRoot, 0o700); err != nil {
		return nil, &CheckoutError{Message: fmt.Sprintf("git_checkout_failed: create private hooks dir: %v", err)}
	}

	// Validate branch names with git check-ref-format --branch before cloning (§3.5).
	for _, r := range gitCfg.Repositories {
		if err := ValidateBranchWithGit(ctx, homeDir, r.DefaultBranch); err != nil {
			return nil, &CheckoutError{Message: fmt.Sprintf("git_checkout_failed: invalid default_branch for %s: %v", r.FullName, err)}
		}
		if r.Ref != "" {
			if err := ValidateBranchWithGit(ctx, homeDir, r.Ref); err != nil {
				return nil, &CheckoutError{Message: fmt.Sprintf("git_checkout_failed: invalid ref for %s: %v", r.FullName, err)}
			}
		}
	}

	mgrCtx, mgrCancel := context.WithCancel(context.Background())
	mgr := &RunManager{
		runDir:       runDir,
		privateDir:   privateDir,
		homeDir:      homeDir,
		hooksRoot:    hooksRoot,
		sessionToken: sessionToken,
		opts:         opts,
		repos:        make([]*CheckedOutRepo, len(gitCfg.Repositories)),
		byDir:        make(map[string]*CheckedOutRepo, len(gitCfg.Repositories)),
		byFullName:   make(map[string]*CheckedOutRepo, len(gitCfg.Repositories)),
		runCancel:    mgrCancel,
	}

	checkoutCtx, checkoutCancel := context.WithTimeout(ctx, opts.CheckoutTimeout)
	defer checkoutCancel()
	go func() {
		select {
		case <-mgrCtx.Done():
			checkoutCancel()
		case <-checkoutCtx.Done():
		}
	}()

	sem := make(chan struct{}, opts.CloneConcurrency)
	var wg sync.WaitGroup
	var errMu sync.Mutex
	var firstErr error
	var emitMu sync.Mutex
	safeEmit := func(ev contracts.HarnessEvent) {
		if emit == nil {
			return
		}
		emitMu.Lock()
		emit(ev)
		emitMu.Unlock()
	}

	setFirstErr := func(e error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = e
			checkoutCancel()
		}
		errMu.Unlock()
	}

	for i, spec := range gitCfg.Repositories {
		idx := i
		repoSpec := spec
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-checkoutCtx.Done():
				return
			}

			ref := repoSpec.EffectiveRef()
			callID := fmt.Sprintf("git-checkout-%d", idx+1)
			safeEmit(contracts.HarnessEvent{
				Kind:       contracts.EventToolStart,
				ToolCallID: callID,
				ToolName:   "git_checkout",
				Arguments: map[string]any{
					"repository":   repoSpec.FullName,
					"ref":          ref,
					"access":       repoSpec.Access,
					"checkout_dir": repoSpec.CheckoutDir,
				},
			})

			checked, err := mgr.checkoutOne(checkoutCtx, repoSpec, gitCfg.Identity)
			if err != nil {
				redactedErr := observability.TruncateRedacted(err.Error(), maxStderrEventBytes, sessionToken)
				safeEmit(contracts.HarnessEvent{
					Kind:       contracts.EventToolEnd,
					ToolCallID: callID,
					ToolName:   "git_checkout",
					Summary:    redactedErr,
				})
				setFirstErr(err)
				return
			}

			mgr.repos[idx] = checked
			summary := fmt.Sprintf("checked out %s into %s/ (branch %s, commit %s)", repoSpec.FullName, repoSpec.CheckoutDir, ref, checked.InitialSHA)
			if checked.InitialSHA == "" {
				summary = fmt.Sprintf("initialized empty repository %s in %s/ (unborn branch %s)", repoSpec.FullName, repoSpec.CheckoutDir, ref)
			}
			safeEmit(contracts.HarnessEvent{
				Kind:       contracts.EventToolEnd,
				ToolCallID: callID,
				ToolName:   "git_checkout",
				Summary:    summary,
			})
		}()
	}
	wg.Wait()

	if firstErr != nil {
		mgr.Cleanup()
		return nil, firstErr
	}

	// Final total disk check across all repositories without following symlinks.
	if total := dirSizeBytes(runDir); total > opts.MaxTotalMB*bytesPerMiB {
		mgr.Cleanup()
		return nil, &CheckoutError{
			Message: fmt.Sprintf("git_checkout_failed: repositories exceed the %d MiB total checkout limit.", opts.MaxTotalMB),
		}
	}

	for _, r := range mgr.repos {
		if r == nil {
			mgr.Cleanup()
			return nil, &CheckoutError{Message: "git_checkout_failed: checkout cancelled before all repositories completed."}
		}
		mgr.byDir[r.Spec.CheckoutDir] = r
		mgr.byFullName[r.Spec.FullName] = r
		if r.Spec.Access == "write" {
			mgr.hasWrite = true
		}
	}
	success = true
	return mgr, nil
}

func (m *RunManager) checkoutOne(ctx context.Context, spec contracts.SFGitRepository, defaultIdent *contracts.SFGitIdentity) (*CheckedOutRepo, error) {
	ref := spec.EffectiveRef()
	ident := spec.EffectiveIdentity(defaultIdent)
	if ident == nil {
		return nil, &CheckoutError{Message: fmt.Sprintf("git_checkout_failed: missing identity for %s.", spec.FullName)}
	}
	targetDir := filepath.Join(m.runDir, spec.CheckoutDir)

	var lastRes gitExecResult
	var lastErr error
	maxAttempts := 2

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, m.formatCheckoutError(spec, ref, gitExecResult{KilledBy: err}, err)
		}
		_ = os.RemoveAll(targetDir)

		args := []string{"clone"}
		if m.opts.CloneDepth > 0 {
			args = append(args, "--depth", fmt.Sprintf("%d", m.opts.CloneDepth))
		}
		args = append(args, "--single-branch", "--no-tags", "--branch", ref, "--", spec.CloneURL, targetDir)

		killCh := make(chan error, 1)
		stopMon := make(chan struct{})
		go m.monitorCloneSize(targetDir, killCh, stopMon)

		res, err := runGit(ctx, gitExecSpec{
			HomeDir:          m.homeDir,
			Args:             args,
			Timeout:          m.opts.CloneTimeout,
			Network:          true,
			CloneURL:         spec.CloneURL,
			SessionToken:     m.sessionToken,
			CredentialHelper: m.opts.CredentialHelperCmd,
			KillCh:           killCh,
		})
		close(stopMon)

		lastRes = res
		lastErr = err

		if err == nil && res.ExitCode == 0 && res.KilledBy == nil {
			break
		}

		// Check if the remote is an empty repository (clone --branch <ref> fails on empty repo).
		if err == nil && res.KilledBy == nil && !res.TimedOut && isMissingRemoteBranch(res.Stderr) {
			isEmpty, emptyErr := m.isRemoteEmpty(ctx, spec.CloneURL)
			if emptyErr == nil && isEmpty {
				if initErr := m.initEmptyRepo(ctx, targetDir, spec.CloneURL, ref); initErr != nil {
					return nil, &CheckoutError{Message: fmt.Sprintf("git_checkout_failed: could not initialize empty repository %s: %s", spec.FullName, observability.TruncateRedacted(initErr.Error(), maxStderrEventBytes, m.sessionToken))}
				}
				lastRes = gitExecResult{ExitCode: 0}
				lastErr = nil
				break
			}
		}

		if attempt < maxAttempts && shouldRetryClone(res, err) && ctx.Err() == nil {
			_ = os.RemoveAll(targetDir)
			continue
		}
		return nil, m.formatCheckoutError(spec, ref, res, err)
	}

	if lastErr != nil || lastRes.ExitCode != 0 || lastRes.KilledBy != nil {
		return nil, m.formatCheckoutError(spec, ref, lastRes, lastErr)
	}

	// Post-clone size check without following symlinks.
	if sz := dirSizeBytes(targetDir); sz > m.opts.MaxRepoMB*bytesPerMiB {
		return nil, &CheckoutError{
			Message: fmt.Sprintf("git_checkout_failed: could not check out %s (branch %s): repository exceeds the %d MiB checkout limit.", spec.FullName, ref, m.opts.MaxRepoMB),
		}
	}

	if err := verifyRealCheckoutDir(m.runDir, targetDir, ""); err != nil {
		return nil, &CheckoutError{Message: fmt.Sprintf("git_checkout_failed: could not check out %s: %v", spec.FullName, err)}
	}

	// Configure non-secret local repository settings (§4.4 & §4.5).
	if err := m.configureLocalRepo(ctx, targetDir, spec, *ident); err != nil {
		return nil, &CheckoutError{Message: fmt.Sprintf("git_checkout_failed: configure %s: %v", spec.FullName, err)}
	}

	// Determine initial HEAD SHA (empty string if empty/unborn repository).
	shaRes, _ := runGit(ctx, gitExecSpec{
		Dir:     targetDir,
		HomeDir: m.homeDir,
		Args:    []string{"rev-parse", "--verify", "HEAD"},
		Timeout: 10 * time.Second,
	})
	initialSHA := ""
	if shaRes.ExitCode == 0 {
		initialSHA = strings.TrimSpace(shaRes.Stdout)
	}

	return &CheckedOutRepo{
		Spec:         spec,
		Identity:     *ident,
		EffectiveRef: ref,
		Dir:          targetDir,
		InitialSHA:   initialSHA,
	}, nil
}

func (m *RunManager) monitorCloneSize(targetDir string, killCh chan<- error, stop <-chan struct{}) {
	ticker := time.NewTicker(m.opts.DiskPollInterval)
	defer ticker.Stop()
	repoLimit := m.opts.MaxRepoMB * bytesPerMiB
	totalLimit := m.opts.MaxTotalMB * bytesPerMiB
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if dirSizeBytes(targetDir) > repoLimit {
				select {
				case killCh <- fmt.Errorf("size_repo:%d", m.opts.MaxRepoMB):
				default:
				}
				return
			}
			if dirSizeBytes(m.runDir) > totalLimit {
				select {
				case killCh <- fmt.Errorf("size_total:%d", m.opts.MaxTotalMB):
				default:
				}
				return
			}
		}
	}
}

func (m *RunManager) isRemoteEmpty(ctx context.Context, cloneURL string) (bool, error) {
	res, err := runGit(ctx, gitExecSpec{
		HomeDir:          m.homeDir,
		Args:             []string{"ls-remote", "--heads", "--", cloneURL},
		Timeout:          m.opts.CloneTimeout,
		Network:          true,
		CloneURL:         cloneURL,
		SessionToken:     m.sessionToken,
		CredentialHelper: m.opts.CredentialHelperCmd,
	})
	if err != nil || res.ExitCode != 0 {
		return false, errors.New("ls-remote failed")
	}
	return strings.TrimSpace(res.Stdout) == "", nil
}

func (m *RunManager) initEmptyRepo(ctx context.Context, targetDir, cloneURL, ref string) error {
	if err := os.MkdirAll(targetDir, 0o700); err != nil {
		return err
	}
	steps := [][]string{
		{"init"},
		{"remote", "add", "origin", "--", cloneURL},
		{"symbolic-ref", "HEAD", "refs/heads/" + ref},
	}
	for _, args := range steps {
		res, err := runGit(ctx, gitExecSpec{
			Dir:     targetDir,
			HomeDir: m.homeDir,
			Args:    args,
			Timeout: 10 * time.Second,
		})
		if err != nil || res.ExitCode != 0 {
			return fmt.Errorf("git %s failed: %s", args[0], res.Stderr)
		}
	}
	return nil
}

func (m *RunManager) configureLocalRepo(ctx context.Context, targetDir string, spec contracts.SFGitRepository, ident contracts.SFGitIdentity) error {
	hooksDir := filepath.Join(m.hooksRoot, spec.CheckoutDir)
	if err := os.MkdirAll(hooksDir, 0o700); err != nil {
		return err
	}

	configs := [][2]string{
		{"remote.origin.url", spec.CloneURL},
		{"user.name", ident.Name},
		{"user.email", ident.Email},
		{"core.hooksPath", hooksDir},
		{"commit.gpgsign", "false"},
		{"tag.gpgsign", "false"},
	}
	if spec.Access == "write" {
		configs = append(configs, [2]string{"remote.origin.pushurl", spec.CloneURL})
	} else {
		// Harness git commands pass -c core.hooksPath=/dev/null, so a pre-push
		// hook would never run. Read-only enforcement lives in git_* tool
		// checks, FileWritePolicy, native-tool guards, this disabled pushurl,
		// and the proxy.
		configs = append(configs,
			[2]string{"remote.origin.pushurl", "disabled://read-only"},
			[2]string{"protocol.disabled.allow", "never"},
		)
	}

	for _, kv := range configs {
		res, err := runGit(ctx, gitExecSpec{
			Dir:     targetDir,
			HomeDir: m.homeDir,
			Args:    []string{"config", "--local", kv[0], kv[1]},
			Timeout: 10 * time.Second,
		})
		if err != nil || res.ExitCode != 0 {
			return fmt.Errorf("git config %s failed", kv[0])
		}
	}
	return nil
}

func isMissingRemoteBranch(stderr string) bool {
	low := strings.ToLower(stderr)
	return strings.Contains(low, "remote branch") && strings.Contains(low, "not found") ||
		strings.Contains(low, "could not find remote branch")
}

func containsHTTPStatus(low, code string) bool {
	// Match Git's status phrases only. Bare digits also appear in temp paths,
	// ports, and clone URLs, and must not be treated as HTTP status codes.
	for _, needle := range []string{
		"returned error: " + code,
		"error: " + code,
		"http status " + code,
		"status code " + code,
	} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}

func isAuthCheckoutFailure(low string) bool {
	return containsHTTPStatus(low, "401") || containsHTTPStatus(low, "403") ||
		strings.Contains(low, "authentication failed") ||
		strings.Contains(low, "terminal prompts disabled") ||
		strings.Contains(low, "forbidden") ||
		strings.Contains(low, "remote: unauthorized")
}

func isRepoNotFoundFailure(low string) bool {
	if containsHTTPStatus(low, "404") || strings.Contains(low, "repository not found") ||
		strings.Contains(low, "remote: not found") {
		return true
	}
	return strings.Contains(low, "repository '") && strings.Contains(low, "not found")
}

func shouldRetryClone(res gitExecResult, err error) bool {
	if res.TimedOut || res.KilledBy != nil {
		return false
	}
	low := strings.ToLower(res.Stderr)
	if err != nil {
		low += " " + strings.ToLower(err.Error())
	}
	// Never retry 401, 403, or 404.
	if isAuthCheckoutFailure(low) || isRepoNotFoundFailure(low) {
		return false
	}
	for _, code := range []string{"502", "503", "504"} {
		if containsHTTPStatus(low, code) {
			return true
		}
	}
	for _, transient := range []string{
		"connection refused", "connection reset", "failed to connect",
		"could not connect", "unexpected eof", "broken pipe",
	} {
		if strings.Contains(low, transient) {
			return true
		}
	}
	return false
}

func (m *RunManager) formatCheckoutError(spec contracts.SFGitRepository, ref string, res gitExecResult, err error) error {
	if res.KilledBy != nil {
		ks := res.KilledBy.Error()
		if strings.HasPrefix(ks, "size_repo:") {
			return &CheckoutError{
				Message: fmt.Sprintf("git_checkout_failed: could not check out %s (branch %s): repository exceeds the %d MiB checkout limit.", spec.FullName, ref, m.opts.MaxRepoMB),
			}
		}
		if strings.HasPrefix(ks, "size_total:") {
			return &CheckoutError{
				Message: fmt.Sprintf("git_checkout_failed: could not check out %s (branch %s): repositories exceed the %d MiB total checkout limit.", spec.FullName, ref, m.opts.MaxTotalMB),
			}
		}
		if errors.Is(res.KilledBy, context.Canceled) {
			return context.Canceled
		}
		if errors.Is(res.KilledBy, context.DeadlineExceeded) {
			return &CheckoutError{
				Message: fmt.Sprintf("git_checkout_failed: could not check out %s (branch %s): timeout.", spec.FullName, ref),
			}
		}
	}
	if res.TimedOut {
		return &CheckoutError{
			Message: fmt.Sprintf("git_checkout_failed: could not check out %s (branch %s): timeout.", spec.FullName, ref),
		}
	}
	raw := strings.TrimSpace(res.Stderr)
	if raw == "" && err != nil {
		raw = err.Error()
	}
	redactedRaw := observability.TruncateRedacted(raw, maxStderrEventBytes, m.sessionToken)
	if redactedRaw != "" {
		slog.Error("git checkout failed",
			"repository", spec.FullName,
			"ref", ref,
			"detail", redactedRaw,
		)
	}

	low := strings.ToLower(res.Stderr)
	if err != nil {
		low += " " + strings.ToLower(err.Error())
	}
	var reason string
	switch {
	case isAuthCheckoutFailure(low):
		reason = "auth failed"
	case isMissingRemoteBranch(res.Stderr) || (strings.Contains(low, "remote branch") && strings.Contains(low, "not found")):
		reason = "ref not found"
	case isRepoNotFoundFailure(low):
		reason = "repository not found"
	default:
		reason = "network or proxy error"
	}
	return &CheckoutError{
		Message: fmt.Sprintf("git_checkout_failed: could not check out %s (branch %s): %s.", spec.FullName, ref, reason),
	}
}

// ReadOnlyRejectMessage returns the exact contract v1 read-only rejection text (§4.5).
func ReadOnlyRejectMessage(fullName string) string {
	return fmt.Sprintf("Push rejected: repository %s is read-only in this workspace. A workspace admin can change it to write access.", fullName)
}

// WorkflowsDisallowedMessage returns the exact contract v1 workflow rejection text (§4.6).
const WorkflowsDisallowedMessage = "Changes to .github/workflows are not allowed for this repository. An organisation admin can enable workflow changes."

// Repos returns all checked-out repositories for this run.
func (m *RunManager) Repos() []*CheckedOutRepo { return m.repos }

// HasWriteRepo reports whether at least one repository in this run has write access.
func (m *RunManager) HasWriteRepo() bool { return m.hasWrite }

// PrivateDir returns the private per-run temporary directory (outside runDir).
func (m *RunManager) PrivateDir() string { return m.privateDir }

// ReadOnlyDirs returns the checkout_dir names of all read-only repositories.
func (m *RunManager) ReadOnlyDirs() []string {
	var out []string
	for _, r := range m.repos {
		if r.Spec.Access == "read" {
			out = append(out, r.Spec.CheckoutDir)
		}
	}
	return out
}

// ResolveRepo looks up a repository in this run by checkout_dir or full_name.
func (m *RunManager) ResolveRepo(name string) (*CheckedOutRepo, error) {
	key := strings.Trim(strings.TrimSpace(name), "/")
	if r, ok := m.byDir[key]; ok {
		return r, nil
	}
	if r, ok := m.byFullName[key]; ok {
		return r, nil
	}
	return nil, fmt.Errorf("unknown repository %q for this run", name)
}

// Cleanup cancels active git operations, clears the in-memory token, and deletes
// both the private temp directory and the run working directory without following symlinks.
func (m *RunManager) Cleanup() {
	if m == nil {
		return
	}
	m.cleanupOnce.Do(func() {
		if m.runCancel != nil {
			m.runCancel()
		}
		m.sessionToken = ""
		if m.privateDir != "" {
			_ = os.RemoveAll(m.privateDir)
		}
		if m.runDir != "" {
			_ = os.RemoveAll(m.runDir)
		}
	})
}
