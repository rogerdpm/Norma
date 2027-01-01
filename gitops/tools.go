package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/norma/contracts"
	"github.com/Autumn-27/norma/observability"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

const (
	maxDiffBytes   = 32 * 1024 // 32 KiB (§4.6)
	maxLogLimit    = 50
	defaultLogLim  = 10
	maxDeepenCount = 200
)

func allowReadTool(context.Context, json.RawMessage, permission.Context) permission.Decision {
	return permission.Allowed()
}

// Tools constructs the agent git_* CoreTools for this run (§4.6).
// Always includes git_status, git_diff, git_log, git_fetch; includes git_branch,
// git_commit, git_push only when at least one repository has write access.
func Tools(mgr *RunManager) []tool.CoreTool {
	out := []tool.CoreTool{
		newGitStatusTool(mgr),
		newGitDiffTool(mgr),
		newGitLogTool(mgr),
		newGitFetchTool(mgr),
	}
	if mgr.HasWriteRepo() {
		out = append(out,
			newGitBranchTool(mgr),
			newGitCommitTool(mgr),
			newGitPushTool(mgr),
		)
	}
	return out
}

// SystemPromptSection formats the exact repository guidance block appended to
// the system prompt for runs with checked-out repositories (§4.6).
func SystemPromptSection(repos []*CheckedOutRepo) string {
	var b strings.Builder
	b.WriteString("Repositories checked out for this run:\n")
	for _, r := range repos {
		fmt.Fprintf(&b, "- %s/ — %s (%s), branch %s, default branch %s, access: %s\n",
			r.Spec.CheckoutDir, r.Spec.FullName, r.Spec.Host, r.EffectiveRef, r.Spec.DefaultBranch, r.Spec.Access)
	}
	b.WriteString("\nUse the git_* tools to inspect these repositories. Commit and push only when the user asks for changes to be saved remotely. Write repositories allow pushing to any branch, including the default branch. Read-only repositories cannot be changed or pushed. This checkout lasts only for the current turn; unpushed work will not be available in the next turn.")
	return b.String()
}

func (m *RunManager) redactOut(s string) string {
	return observability.RedactOutput(s, m.sessionToken)
}

func (m *RunManager) redactErr(s string) string {
	return observability.TruncateRedacted(s, maxStderrEventBytes, m.sessionToken)
}

// verifyOriginMatches checks that remote.origin.url still equals the payload's clone_url (§5).
func (m *RunManager) verifyOriginMatches(ctx context.Context, r *CheckedOutRepo) error {
	res, err := runGit(ctx, gitExecSpec{
		Dir:      r.Dir,
		HomeDir:  m.homeDir,
		GitDir:   r.GitDir,
		WorkTree: r.Dir,
		Args:     []string{"config", "--local", "--get", "remote.origin.url"},
		Timeout:  10 * time.Second,
	})
	if err != nil || res.ExitCode != 0 {
		return errors.New("could not verify origin remote URL")
	}
	if strings.TrimSpace(res.Stdout) != r.Spec.CloneURL {
		return errors.New("remote.origin.url does not match run payload clone_url")
	}
	return nil
}

func validateRepoRelPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", errors.New("path must not be empty")
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, "-") || strings.ContainsRune(p, 0) || strings.ContainsRune(p, '\\') || filepath.IsAbs(p) {
		return "", fmt.Errorf("invalid repository path %q", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." || strings.EqualFold(seg, ".git") {
			return "", fmt.Errorf("path %q is not allowed", p)
		}
	}
	return p, nil
}

func splitNULPaths(out string) []string {
	if out == "" {
		return nil
	}
	parts := strings.Split(out, "\x00")
	paths := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths
}

func touchesWorkflows(paths []string) bool {
	for _, p := range paths {
		clean := strings.TrimPrefix(p, "./")
		low := strings.ToLower(clean)
		if low == ".github/workflows" || strings.HasPrefix(low, ".github/workflows/") {
			return true
		}
	}
	return false
}

func newGitStatusTool(mgr *RunManager) tool.CoreTool {
	return tool.Build(tool.Spec{
		Name:        "git_status",
		Description: "Show the current branch, short status, and ahead/behind counts for a checked-out repository.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"repository": map[string]any{"type": "string", "description": "Repository checkout_dir or full_name (owner/repo)."},
			},
			"required": []any{"repository"},
		},
		ReadOnly:    func(json.RawMessage) bool { return true },
		Concurrent:  func(json.RawMessage) bool { return true },
		Permissions: allowReadTool,
		Run: func(ctx context.Context, in json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var args struct {
				Repository string `json:"repository"`
			}
			if err := json.Unmarshal(in, &args); err != nil {
				return tool.Errorf("Error: invalid arguments"), nil
			}
			repo, err := mgr.ResolveRepo(args.Repository)
			if err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			repo.mu.Lock()
			defer repo.mu.Unlock()
			if err := verifyRealCheckoutDir(mgr.runDir, repo.Dir, repo.GitDir); err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			res, err := runGit(ctx, gitExecSpec{
				Dir:      repo.Dir,
				HomeDir:  mgr.homeDir,
				GitDir:   repo.GitDir,
				WorkTree: repo.Dir,
				Args:     []string{"status", "--short", "--branch"},
				Timeout:  mgr.opts.CloneTimeout,
			})
			if err != nil || res.ExitCode != 0 {
				return tool.Errorf("Error: " + mgr.redactErr(res.Stderr)), nil
			}
			return tool.Text(mgr.redactOut(strings.TrimRight(res.Stdout, "\n"))), nil
		},
	})
}

func newGitDiffTool(mgr *RunManager) tool.CoreTool {
	return tool.Build(tool.Spec{
		Name:        "git_diff",
		Description: "Show git diff for a checked-out repository (truncated to 32 KiB).",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"repository": map[string]any{"type": "string", "description": "Repository checkout_dir or full_name."},
				"path":       map[string]any{"type": "string", "description": "Optional relative file/directory path."},
				"staged":     map[string]any{"type": "boolean", "description": "Show staged changes (--cached)."},
			},
			"required": []any{"repository"},
		},
		ReadOnly:    func(json.RawMessage) bool { return true },
		Concurrent:  func(json.RawMessage) bool { return true },
		Permissions: allowReadTool,
		Run: func(ctx context.Context, in json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var args struct {
				Repository string `json:"repository"`
				Path       string `json:"path"`
				Staged     bool   `json:"staged"`
			}
			if err := json.Unmarshal(in, &args); err != nil {
				return tool.Errorf("Error: invalid arguments"), nil
			}
			repo, err := mgr.ResolveRepo(args.Repository)
			if err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			gitArgs := []string{"diff"}
			if args.Staged {
				gitArgs = append(gitArgs, "--cached")
			}
			if strings.TrimSpace(args.Path) != "" {
				clean, perr := validateRepoRelPath(args.Path)
				if perr != nil {
					return tool.Errorf("Error: " + perr.Error()), nil
				}
				gitArgs = append(gitArgs, "--", clean)
			}
			repo.mu.Lock()
			defer repo.mu.Unlock()
			if err := verifyRealCheckoutDir(mgr.runDir, repo.Dir, repo.GitDir); err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			res, err := runGit(ctx, gitExecSpec{
				Dir:            repo.Dir,
				HomeDir:        mgr.homeDir,
				GitDir:         repo.GitDir,
				WorkTree:       repo.Dir,
				Args:           gitArgs,
				Timeout:        mgr.opts.CloneTimeout,
				MaxStdoutBytes: maxDiffBytes + 4096,
			})
			if err != nil || res.ExitCode != 0 {
				return tool.Errorf("Error: " + mgr.redactErr(res.Stderr)), nil
			}
			out := mgr.redactOut(res.Stdout)
			if out == "" {
				return tool.Text("(no diff)"), nil
			}
			if len(out) > maxDiffBytes || res.StdoutTruncated {
				cut := len(out)
				if cut > maxDiffBytes {
					cut = maxDiffBytes
				}
				for cut > 0 && (out[cut]&0xC0) == 0x80 {
					cut--
				}
				out = out[:cut] + "\n... [diff truncated at 32 KiB]"
			}
			return tool.Text(out), nil
		},
	})
}

func newGitLogTool(mgr *RunManager) tool.CoreTool {
	return tool.Build(tool.Spec{
		Name:        "git_log",
		Description: "Show recent commits (SHA, author, subject) for a checked-out repository.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"repository": map[string]any{"type": "string", "description": "Repository checkout_dir or full_name."},
				"limit":      map[string]any{"type": "integer", "description": "Number of commits (default 10, max 50)."},
			},
			"required": []any{"repository"},
		},
		ReadOnly:    func(json.RawMessage) bool { return true },
		Concurrent:  func(json.RawMessage) bool { return true },
		Permissions: allowReadTool,
		Run: func(ctx context.Context, in json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var args struct {
				Repository string `json:"repository"`
				Limit      int    `json:"limit"`
			}
			if err := json.Unmarshal(in, &args); err != nil {
				return tool.Errorf("Error: invalid arguments"), nil
			}
			repo, err := mgr.ResolveRepo(args.Repository)
			if err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			lim := args.Limit
			if lim <= 0 {
				lim = defaultLogLim
			}
			if lim > maxLogLimit {
				lim = maxLogLimit
			}
			repo.mu.Lock()
			defer repo.mu.Unlock()
			if err := verifyRealCheckoutDir(mgr.runDir, repo.Dir, repo.GitDir); err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			res, err := runGit(ctx, gitExecSpec{
				Dir:      repo.Dir,
				HomeDir:  mgr.homeDir,
				GitDir:   repo.GitDir,
				WorkTree: repo.Dir,
				Args:     []string{"log", "-n", strconv.Itoa(lim), "--format=%H %an <%ae> %s"},
				Timeout:  mgr.opts.CloneTimeout,
			})
			if err != nil || res.ExitCode != 0 {
				low := strings.ToLower(res.Stderr)
				if strings.Contains(low, "does not have any commits") {
					return tool.Text("(no commits yet)"), nil
				}
				return tool.Errorf("Error: " + mgr.redactErr(res.Stderr)), nil
			}
			return tool.Text(mgr.redactOut(strings.TrimRight(res.Stdout, "\n"))), nil
		},
	})
}

func newGitFetchTool(mgr *RunManager) tool.CoreTool {
	return tool.Build(tool.Spec{
		Name:        "git_fetch",
		Description: "Fetch updates or deepen shallow history from origin without overwriting local changes.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"repository": map[string]any{"type": "string", "description": "Repository checkout_dir or full_name."},
				"branch":     map[string]any{"type": "string", "description": "Optional branch name to fetch."},
				"deepen":     map[string]any{"type": "integer", "description": "Optional number of commits to deepen shallow history (1..200)."},
			},
			"required": []any{"repository"},
		},
		ReadOnly:    func(json.RawMessage) bool { return true },
		Concurrent:  func(json.RawMessage) bool { return false },
		Permissions: allowReadTool,
		Run: func(ctx context.Context, in json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var args struct {
				Repository string `json:"repository"`
				Branch     string `json:"branch"`
				Deepen     int    `json:"deepen"`
			}
			if err := json.Unmarshal(in, &args); err != nil {
				return tool.Errorf("Error: invalid arguments"), nil
			}
			repo, err := mgr.ResolveRepo(args.Repository)
			if err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			if args.Branch != "" {
				if err := contracts.ValidateGitBranchName(args.Branch); err != nil {
					return tool.Errorf("Error: " + err.Error()), nil
				}
				if err := ValidateBranchWithGit(ctx, mgr.homeDir, args.Branch); err != nil {
					return tool.Errorf("Error: " + err.Error()), nil
				}
			}
			if args.Deepen < 0 || args.Deepen > maxDeepenCount {
				return tool.Errorf(fmt.Sprintf("Error: deepen must be between 1 and %d", maxDeepenCount)), nil
			}

			repo.mu.Lock()
			defer repo.mu.Unlock()
			if err := verifyRealCheckoutDir(mgr.runDir, repo.Dir, repo.GitDir); err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			if err := mgr.verifyOriginMatches(ctx, repo); err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}

			gitArgs := []string{"fetch", "--no-tags"}
			if args.Deepen > 0 {
				gitArgs = append(gitArgs, "--deepen="+strconv.Itoa(args.Deepen))
			}
			fetchBranch := args.Branch
			if fetchBranch == "" {
				fetchBranch = repo.EffectiveRef
			}
			gitArgs = append(gitArgs, "--", repo.Spec.CloneURL, "+refs/heads/"+fetchBranch+":refs/remotes/origin/"+fetchBranch)

			res, err := runGit(ctx, gitExecSpec{
				Dir:              repo.Dir,
				HomeDir:          mgr.homeDir,
				GitDir:           repo.GitDir,
				WorkTree:         repo.Dir,
				Args:             gitArgs,
				Timeout:          mgr.opts.CloneTimeout,
				Network:          true,
				CloneURL:         repo.Spec.CloneURL,
				SessionToken:     mgr.sessionToken,
				CredentialHelper: mgr.opts.CredentialHelperCmd,
			})
			if err != nil || res.ExitCode != 0 {
				return tool.Errorf("Error: " + mgr.redactErr(res.Stderr)), nil
			}
			out := strings.TrimSpace(mgr.redactOut(res.Stdout + "\n" + res.Stderr))
			if out == "" {
				out = "Fetched from origin."
			}
			return tool.Text(out), nil
		},
	})
}

func newGitBranchTool(mgr *RunManager) tool.CoreTool {
	return tool.Build(tool.Spec{
		Name:        "git_branch",
		Description: "Switch to a local branch (or create one from HEAD when create=true) in a write repository.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"repository": map[string]any{"type": "string", "description": "Repository checkout_dir or full_name."},
				"name":       map[string]any{"type": "string", "description": "Target branch name."},
				"create":     map[string]any{"type": "boolean", "description": "Create branch from HEAD if true."},
			},
			"required": []any{"repository", "name"},
		},
		Run: func(ctx context.Context, in json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var args struct {
				Repository string `json:"repository"`
				Name       string `json:"name"`
				Create     bool   `json:"create"`
			}
			if err := json.Unmarshal(in, &args); err != nil {
				return tool.Errorf("Error: invalid arguments"), nil
			}
			repo, err := mgr.ResolveRepo(args.Repository)
			if err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			if repo.Spec.Access != "write" {
				return tool.Errorf(ReadOnlyRejectMessage(repo.Spec.FullName)), nil
			}
			if err := contracts.ValidateGitBranchName(args.Name); err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			if err := ValidateBranchWithGit(ctx, mgr.homeDir, args.Name); err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}

			repo.mu.Lock()
			defer repo.mu.Unlock()
			if err := verifyRealCheckoutDir(mgr.runDir, repo.Dir, repo.GitDir); err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}

			var gitArgs []string
			if args.Create {
				gitArgs = []string{"switch", "-c", args.Name}
			} else {
				gitArgs = []string{"switch", args.Name}
			}
			res, err := runGit(ctx, gitExecSpec{
				Dir:      repo.Dir,
				HomeDir:  mgr.homeDir,
				GitDir:   repo.GitDir,
				WorkTree: repo.Dir,
				Args:     gitArgs,
				Timeout:  mgr.opts.CloneTimeout,
			})
			if err != nil || res.ExitCode != 0 {
				return tool.Errorf("Error: " + mgr.redactErr(res.Stderr)), nil
			}
			return tool.Text(fmt.Sprintf("Switched to branch %s in %s", args.Name, repo.Spec.FullName)), nil
		},
	})
}

func newGitCommitTool(mgr *RunManager) tool.CoreTool {
	return tool.Build(tool.Spec{
		Name:        "git_commit",
		Description: "Stage specified paths (or all changes if omitted) and create a commit with the workspace's configured identity.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"repository": map[string]any{"type": "string", "description": "Repository checkout_dir or full_name."},
				"message":    map[string]any{"type": "string", "description": "Commit message."},
				"paths": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "Optional relative paths to stage; omit to stage all changes.",
				},
			},
			"required": []any{"repository", "message"},
		},
		Run: func(ctx context.Context, in json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var args struct {
				Repository string   `json:"repository"`
				Message    string   `json:"message"`
				Paths      []string `json:"paths"`
			}
			if err := json.Unmarshal(in, &args); err != nil {
				return tool.Errorf("Error: invalid arguments"), nil
			}
			repo, err := mgr.ResolveRepo(args.Repository)
			if err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			if repo.Spec.Access != "write" {
				return tool.Errorf(ReadOnlyRejectMessage(repo.Spec.FullName)), nil
			}
			msg := strings.TrimSpace(args.Message)
			if msg == "" {
				return tool.Errorf("Error: commit message must not be empty"), nil
			}

			var cleanPaths []string
			for _, p := range args.Paths {
				cp, perr := validateRepoRelPath(p)
				if perr != nil {
					return tool.Errorf("Error: " + perr.Error()), nil
				}
				cleanPaths = append(cleanPaths, cp)
			}

			repo.mu.Lock()
			defer repo.mu.Unlock()
			if err := verifyRealCheckoutDir(mgr.runDir, repo.Dir, repo.GitDir); err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}

			addArgs := []string{"add", "-A", "--"}
			if len(cleanPaths) > 0 {
				addArgs = append([]string{"add", "--"}, cleanPaths...)
			} else {
				addArgs = append(addArgs, ".")
			}
			addRes, err := runGit(ctx, gitExecSpec{
				Dir:      repo.Dir,
				HomeDir:  mgr.homeDir,
				GitDir:   repo.GitDir,
				WorkTree: repo.Dir,
				Args:     addArgs,
				Timeout:  mgr.opts.CloneTimeout,
			})
			if err != nil || addRes.ExitCode != 0 {
				return tool.Errorf("Error staging files: " + mgr.redactErr(addRes.Stderr)), nil
			}

			// Check staged files list using NUL-delimited, rename-disabled output so quoted/renamed paths cannot bypass policy.
			stagedRes, err := runGit(ctx, gitExecSpec{
				Dir:      repo.Dir,
				HomeDir:  mgr.homeDir,
				GitDir:   repo.GitDir,
				WorkTree: repo.Dir,
				Args:     []string{"diff", "--cached", "--name-only", "--no-renames", "-z"},
				Timeout:  10 * time.Second,
			})
			if err != nil || stagedRes.ExitCode != 0 {
				return tool.Errorf("Error inspecting staged changes: " + mgr.redactErr(stagedRes.Stderr)), nil
			}
			if stagedRes.StdoutTruncated {
				return tool.Errorf("Error inspecting staged changes: changed file list exceeded inspection buffer limit"), nil
			}
			stagedFiles := splitNULPaths(stagedRes.Stdout)
			if len(stagedFiles) == 0 {
				return tool.Text("Nothing to commit, working tree clean."), nil
			}

			if !repo.Spec.AllowWorkflows && touchesWorkflows(stagedFiles) {
				// Unstage so rejected workflow edits don't linger staged.
				_, _ = runGit(ctx, gitExecSpec{Dir: repo.Dir, HomeDir: mgr.homeDir, GitDir: repo.GitDir, WorkTree: repo.Dir, Args: []string{"reset", "--", ".github/workflows"}, Timeout: 10 * time.Second})
				return tool.Errorf(WorkflowsDisallowedMessage), nil
			}

			commitArgs := []string{
				"-c", "user.name=" + repo.Identity.Name,
				"-c", "user.email=" + repo.Identity.Email,
				"-c", "commit.gpgsign=false",
				"commit", "-m", msg,
			}
			cRes, err := runGit(ctx, gitExecSpec{
				Dir:      repo.Dir,
				HomeDir:  mgr.homeDir,
				GitDir:   repo.GitDir,
				WorkTree: repo.Dir,
				Args:     commitArgs,
				Timeout:  mgr.opts.CloneTimeout,
			})
			if err != nil || cRes.ExitCode != 0 {
				return tool.Errorf("Error committing: " + mgr.redactErr(cRes.Stderr)), nil
			}

			shaRes, _ := runGit(ctx, gitExecSpec{
				Dir:      repo.Dir,
				HomeDir:  mgr.homeDir,
				GitDir:   repo.GitDir,
				WorkTree: repo.Dir,
				Args:     []string{"rev-parse", "HEAD"},
				Timeout:  10 * time.Second,
			})
			sha := strings.TrimSpace(shaRes.Stdout)
			return tool.Text(fmt.Sprintf("Committed %s in %s", sha, repo.Spec.FullName)), nil
		},
	})
}

func newGitPushTool(mgr *RunManager) tool.CoreTool {
	return tool.Build(tool.Spec{
		Name:        "git_push",
		Description: "Push HEAD to refs/heads/<branch> on origin (no force push, tags, or branch deletion).",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"repository": map[string]any{"type": "string", "description": "Repository checkout_dir or full_name."},
				"branch":     map[string]any{"type": "string", "description": "Optional target branch (defaults to current branch)."},
			},
			"required": []any{"repository"},
		},
		Run: func(ctx context.Context, in json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var args struct {
				Repository string `json:"repository"`
				Branch     string `json:"branch"`
			}
			if err := json.Unmarshal(in, &args); err != nil {
				return tool.Errorf("Error: invalid arguments"), nil
			}
			repo, err := mgr.ResolveRepo(args.Repository)
			if err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			if repo.Spec.Access != "write" {
				return tool.Errorf(ReadOnlyRejectMessage(repo.Spec.FullName)), nil
			}

			repo.mu.Lock()
			defer repo.mu.Unlock()
			if err := verifyRealCheckoutDir(mgr.runDir, repo.Dir, repo.GitDir); err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			if err := mgr.verifyOriginMatches(ctx, repo); err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}

			branch := strings.TrimSpace(args.Branch)
			if branch == "" {
				brRes, berr := runGit(ctx, gitExecSpec{
					Dir:      repo.Dir,
					HomeDir:  mgr.homeDir,
					GitDir:   repo.GitDir,
					WorkTree: repo.Dir,
					Args:     []string{"symbolic-ref", "--short", "HEAD"},
					Timeout:  10 * time.Second,
				})
				if berr != nil || brRes.ExitCode != 0 || strings.TrimSpace(brRes.Stdout) == "" {
					return tool.Errorf("Error: HEAD is detached; specify branch explicitly"), nil
				}
				branch = strings.TrimSpace(brRes.Stdout)
			}
			if err := contracts.ValidateGitBranchName(branch); err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			if err := ValidateBranchWithGit(ctx, mgr.homeDir, branch); err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}

			// Verify workflow file policy against diff between initial checkout and HEAD (§4.6).
			// Fail closed on inspection errors or buffer overflow so allow_workflows=false cannot be bypassed.
			if !repo.Spec.AllowWorkflows {
				var diffArgs []string
				if repo.InitialSHA != "" {
					diffArgs = []string{"diff", "--name-only", "--no-renames", "-z", repo.InitialSHA + "..HEAD"}
				} else {
					diffArgs = []string{"ls-tree", "-r", "--name-only", "-z", "HEAD"}
				}
				dRes, derr := runGit(ctx, gitExecSpec{
					Dir:      repo.Dir,
					HomeDir:  mgr.homeDir,
					GitDir:   repo.GitDir,
					WorkTree: repo.Dir,
					Args:     diffArgs,
					Timeout:  10 * time.Second,
				})
				if derr != nil || dRes.ExitCode != 0 {
					return tool.Errorf("Error verifying workflow policy before push: " + mgr.redactErr(dRes.Stderr)), nil
				}
				if dRes.StdoutTruncated {
					return tool.Errorf("Error verifying workflow policy before push: changed file list exceeded inspection buffer limit"), nil
				}
				if touchesWorkflows(splitNULPaths(dRes.Stdout)) {
					return tool.Errorf(WorkflowsDisallowedMessage), nil
				}
			}

			// Always push explicitly to the payload's clone_url; never force push.
			pushRes, err := runGit(ctx, gitExecSpec{
				Dir:              repo.Dir,
				HomeDir:          mgr.homeDir,
				GitDir:           repo.GitDir,
				WorkTree:         repo.Dir,
				Args:             []string{"push", "--", repo.Spec.CloneURL, "HEAD:refs/heads/" + branch},
				Timeout:          mgr.opts.CloneTimeout,
				Network:          true,
				CloneURL:         repo.Spec.CloneURL,
				SessionToken:     mgr.sessionToken,
				CredentialHelper: mgr.opts.CredentialHelperCmd,
			})
			if err != nil || pushRes.ExitCode != 0 {
				low := strings.ToLower(pushRes.Stderr)
				if strings.Contains(low, "non-fast-forward") || strings.Contains(low, "fetch first") || strings.Contains(low, "[rejected]") {
					return tool.Errorf(fmt.Sprintf("Push rejected (non-fast-forward) for %s branch %s: remote branch has new commits. Use git_fetch and reconcile changes before pushing again. %s", repo.Spec.FullName, branch, mgr.redactErr(pushRes.Stderr))), nil
				}
				return tool.Errorf("Push failed: " + mgr.redactErr(pushRes.Stderr)), nil
			}

			shaRes, _ := runGit(ctx, gitExecSpec{
				Dir:      repo.Dir,
				HomeDir:  mgr.homeDir,
				GitDir:   repo.GitDir,
				WorkTree: repo.Dir,
				Args:     []string{"rev-parse", "HEAD"},
				Timeout:  10 * time.Second,
			})
			sha := strings.TrimSpace(shaRes.Stdout)
			return tool.Text(fmt.Sprintf("Pushed %s to %s branch %s", sha, repo.Spec.FullName, branch)), nil
		},
	})
}
