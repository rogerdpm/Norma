package gitops_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/contracts"
	"github.com/Autumn-27/norma/gitops"
	"github.com/Autumn-27/norma/observability"
	"github.com/Autumn-27/norma/sandbox"
	"github.com/Autumn-27/norma/tool"
)

var (
	normaBinOnce sync.Once
	normaBinPath string
	normaBinErr  error
)

func buildNormaBinary(t *testing.T) string {
	t.Helper()
	normaBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "norma-test-bin-*")
		if err != nil {
			normaBinErr = err
			return
		}
		bin := filepath.Join(dir, "norma")
		cmd := exec.Command("go", "build", "-o", bin, "../cmd/norma")
		if out, err := cmd.CombinedOutput(); err != nil {
			normaBinErr = errors.New(string(out) + ": " + err.Error())
			return
		}
		normaBinPath = bin
	})
	if normaBinErr != nil {
		t.Fatalf("build cmd/norma: %v", normaBinErr)
	}
	return normaBinPath
}

func intPtr(v int) *int { return &v }

func callTool(t *testing.T, reg *tool.Registry, name string, args map[string]any) tool.Result {
	t.Helper()
	ct, ok := reg.Get(name)
	if !ok {
		t.Fatalf("tool %q not registered", name)
	}
	raw, _ := json.Marshal(args)
	res, err := ct.Call(context.Background(), raw, &tool.ToolContext{})
	if err != nil {
		t.Fatalf("tool %s error: %v", name, err)
	}
	return res
}

func baseGitConfig(p *stubGitProxy, repos ...contracts.SFGitRepository) *contracts.SFGitConfig {
	return &contracts.SFGitConfig{
		Version:      intPtr(1),
		ProxyBaseURL: p.proxyBaseURL(),
		Repositories: repos,
		Identity: &contracts.SFGitIdentity{
			Mode:  "app",
			Name:  "acme-sf[bot]",
			Email: "123+acme-sf[bot]@users.noreply.github.com",
		},
	}
}

func TestValidationMatrix(t *testing.T) {
	p := newStubGitProxy(t, "gitc_1", "tok-1")
	validRepo := contracts.SFGitRepository{
		ID:            "repo_1",
		ConnectionID:  "gitc_1",
		Host:          "github.com",
		FullName:      "acme/api",
		CloneURL:      p.cloneURL("acme/api"),
		APIBaseURL:    p.proxyBaseURL() + "/gitapi-gitc_1",
		DefaultBranch: "main",
		Ref:           "main",
		Access:        "write",
		CheckoutDir:   "api",
	}

	if err := baseGitConfig(p, validRepo).Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	// Unsupported version.
	bad := baseGitConfig(p, validRepo)
	bad.Version = intPtr(2)
	if err := bad.Validate(); err == nil {
		t.Error("expected error for version=2")
	}

	// Invalid access.
	r := validRepo
	r.Access = "admin"
	if err := baseGitConfig(p, r).Validate(); err == nil {
		t.Error("expected error for access=admin")
	}

	// Duplicate dirs case-insensitively.
	r2 := validRepo
	r2.ID = "repo_2"
	r2.CheckoutDir = "API"
	if err := baseGitConfig(p, validRepo, r2).Validate(); err == nil {
		t.Error("expected error for case-insensitive duplicate checkout_dir")
	}

	// Path traversal checkout_dir.
	for _, badDir := range []string{"..", ".", ".git", "-evil", "a/b"} {
		r := validRepo
		r.CheckoutDir = badDir
		if err := baseGitConfig(p, r).Validate(); err == nil {
			t.Errorf("expected error for checkout_dir=%q", badDir)
		}
	}

	// Option-like branch name.
	r = validRepo
	r.Ref = "--upload-pack=evil"
	if err := baseGitConfig(p, r).Validate(); err == nil {
		t.Error("expected error for option-like ref")
	}

	// Direct GitHub URL rejected.
	r = validRepo
	r.CloneURL = "https://github.com/acme/api.git"
	if err := baseGitConfig(p, r).Validate(); err == nil {
		t.Error("expected error for direct github.com URL")
	}

	// >20 repositories rejected naming the limit.
	many := make([]contracts.SFGitRepository, 21)
	for i := range many {
		ri := validRepo
		ri.ID = "repo_" + string(rune('a'+i))
		ri.CheckoutDir = "dir_" + string(rune('a'+i))
		many[i] = ri
	}
	if err := baseGitConfig(p, many...).Validate(); err == nil || !strings.Contains(err.Error(), "20") {
		t.Errorf("expected >20 repo limit error, got %v", err)
	}
}

func TestCredentialHelperHostAndPathIsolation(t *testing.T) {
	bin := buildNormaBinary(t)
	tf, err := gitops.CreateTokenFile("secret-session-xyz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tf.Close() }()

	runHelper := func(action, stdin string) string {
		cmd := exec.Command(bin, "git-credential-helper", action)
		cmd.Stdin = strings.NewReader(stdin)
		cmd.ExtraFiles = []*os.File{tf}
		cmd.Env = []string{
			"SF_GIT_TOKEN_FD=3",
			"SF_GIT_EXPECTED_PROTOCOL=http",
			"SF_GIT_EXPECTED_HOST=127.0.0.1:8081",
			"SF_GIT_EXPECTED_PATH=v1/connectors/git-gitc_1/acme/api.git",
		}
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("helper %s failed: %v", action, err)
		}
		return string(out)
	}

	// Exact match -> returns token.
	got := runHelper("get", "protocol=http\nhost=127.0.0.1:8081\npath=v1/connectors/git-gitc_1/acme/api.git\n\n")
	if !strings.Contains(got, "username=x-access-token\npassword=secret-session-xyz\n") {
		t.Fatalf("expected credentials on match, got %q", got)
	}
	// Repeated pread works too.
	got2 := runHelper("get", "protocol=http\nhost=127.0.0.1:8081\npath=v1/connectors/git-gitc_1/acme/api.git/info/refs\n\n")
	if !strings.Contains(got2, "password=secret-session-xyz") {
		t.Fatalf("second pread failed: %q", got2)
	}
	// Different host -> empty.
	if out := runHelper("get", "protocol=http\nhost=github.com\npath=v1/connectors/git-gitc_1/acme/api.git\n\n"); out != "" {
		t.Fatalf("leaked credential to wrong host: %q", out)
	}
	// Different path -> empty.
	if out := runHelper("get", "protocol=http\nhost=127.0.0.1:8081\npath=v1/connectors/git-gitc_1/acme/other.git\n\n"); out != "" {
		t.Fatalf("leaked credential to wrong path: %q", out)
	}
	// store/erase -> ignored.
	if out := runHelper("store", "protocol=http\nhost=127.0.0.1:8081\npath=v1/connectors/git-gitc_1/acme/api.git\n\n"); out != "" {
		t.Fatalf("store should output nothing, got %q", out)
	}
}

func TestCheckoutWriteReadWorkflowNonFFAndCleanup(t *testing.T) {
	bin := buildNormaBinary(t)
	token := "fake-session-token-987654321"
	p := newStubGitProxy(t, "gitc_1", token)
	p.createRepo("acme/api", false, map[string]map[string]string{
		"main":    {"README.md": "hello api\n"},
		"develop": {"README.md": "develop branch\n"},
	})
	p.createRepo("acme/docs", true, map[string]map[string]string{
		"main": {"GUIDE.md": "read only docs\n"},
	})
	p.createRepo("acme/empty", false, nil)

	parentSessionDir := t.TempDir()
	runDir := filepath.Join(parentSessionDir, "run-1")

	gitCfg := baseGitConfig(p,
		contracts.SFGitRepository{
			ID:            "repo_api",
			ConnectionID:  "gitc_1",
			Host:          "github.com",
			FullName:      "acme/api",
			CloneURL:      p.cloneURL("acme/api"),
			APIBaseURL:    p.proxyBaseURL() + "/gitapi-gitc_1",
			DefaultBranch: "main",
			// Omit Ref to verify fallback to DefaultBranch (§6 case 5).
			Access:         "write",
			AllowWorkflows: false,
			CheckoutDir:    "api",
		},
		contracts.SFGitRepository{
			ID:            "repo_docs",
			ConnectionID:  "gitc_1",
			Host:          "github.com",
			FullName:      "acme/docs",
			CloneURL:      p.cloneURL("acme/docs"),
			APIBaseURL:    p.proxyBaseURL() + "/gitapi-gitc_1",
			DefaultBranch: "main",
			Ref:           "main",
			Access:        "read",
			CheckoutDir:   "docs",
		},
		contracts.SFGitRepository{
			ID:            "repo_empty",
			ConnectionID:  "gitc_1",
			Host:          "github.com",
			FullName:      "acme/empty",
			CloneURL:      p.cloneURL("acme/empty"),
			APIBaseURL:    p.proxyBaseURL() + "/gitapi-gitc_1",
			DefaultBranch: "main",
			Ref:           "main",
			Access:        "write",
			CheckoutDir:   "empty",
		},
	)

	opts := gitops.DefaultOptions()
	opts.CredentialHelperCmd = bin + " git-credential-helper"

	var checkoutEvents []contracts.HarnessEvent
	mgr, err := gitops.CheckoutAll(context.Background(), runDir, gitCfg, token, opts, func(ev contracts.HarnessEvent) {
		checkoutEvents = append(checkoutEvents, ev)
	})
	if err != nil {
		t.Fatalf("CheckoutAll failed: %v", err)
	}
	privDir := mgr.PrivateDir()

	// Verify 6 checkout events (start + end for each of 3 repos).
	if len(checkoutEvents) != 6 {
		t.Fatalf("got %d checkout events, want 6", len(checkoutEvents))
	}

	// Verify file write guards block read-only checkout dir AND .git internals.
	allTools := append(
		sandbox.ConfinedToolsWithPolicy(runDir, sandbox.FileWritePolicy{
			BlockDotGit:  true,
			ReadOnlyDirs: mgr.ReadOnlyDirs(),
		}),
		gitops.Tools(mgr)...,
	)
	reg := tool.NewRegistry(allTools...)

	if r := callTool(t, reg, "write_file", map[string]any{"path": "docs/GUIDE.md", "content": "hack"}); !r.IsError {
		t.Fatal("expected write_file into read-only checkout to fail")
	}
	if r := callTool(t, reg, "write_file", map[string]any{"path": "api/.git/config", "content": "hack"}); !r.IsError {
		t.Fatal("expected write_file into .git to fail")
	}
	if r := callTool(t, reg, "read_file", map[string]any{"path": "docs/GUIDE.md"}); r.IsError {
		t.Fatalf("expected read_file on read-only repo to succeed: %v", r)
	}

	// Read-only git write tools fail with exact message and direct git push fails locally.
	wantRO := gitops.ReadOnlyRejectMessage("acme/docs")
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"git_commit", map[string]any{"repository": "docs", "message": "nope"}},
		{"git_branch", map[string]any{"repository": "docs", "name": "feat", "create": true}},
		{"git_push", map[string]any{"repository": "docs"}},
	} {
		r := callTool(t, reg, tc.name, tc.args)
		if !r.IsError || !strings.Contains(r.Content[0].Text, wantRO) {
			t.Errorf("%s on read repo = %+v, want %q", tc.name, r, wantRO)
		}
	}
	directPush := exec.Command("git", "push")
	directPush.Dir = filepath.Join(runDir, "docs")
	directPush.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_TERMINAL_PROMPT=0"}
	if out, err := directPush.CombinedOutput(); err == nil {
		t.Fatalf("direct git push on read-only repo unexpectedly succeeded: %s", string(out))
	}
	// Stub must have seen ZERO receive-pack requests for acme/docs.
	for _, req := range p.recorded() {
		if req.ReceivePack && strings.Contains(req.Path, "acme/docs") {
			t.Fatalf("stub saw git-receive-pack for read-only repo: %+v", req)
		}
	}

	// Workflow-file change refused when allow_workflows=false.
	if r := callTool(t, reg, "write_file", map[string]any{"path": "api/.github/workflows/ci.yml", "content": "name: ci\n"}); r.IsError {
		t.Fatalf("write_file workflow: %v", r)
	}
	if r := callTool(t, reg, "git_commit", map[string]any{"repository": "api", "message": "add workflow"}); !r.IsError || !strings.Contains(r.Content[0].Text, gitops.WorkflowsDisallowedMessage) {
		t.Fatalf("expected workflow rejection, got %+v", r)
	}
	_ = os.RemoveAll(filepath.Join(runDir, "api", ".github"))

	// Write repo: edit, commit, push to default branch (main) succeeds.
	if r := callTool(t, reg, "write_file", map[string]any{"path": "api/README.md", "content": "fixed typo\n"}); r.IsError {
		t.Fatalf("write_file api: %v", r)
	}
	if r := callTool(t, reg, "git_commit", map[string]any{"repository": "acme/api", "message": "fix typo"}); r.IsError {
		t.Fatalf("git_commit api: %v", r)
	}
	if r := callTool(t, reg, "git_push", map[string]any{"repository": "api"}); r.IsError {
		t.Fatalf("git_push main: %v", r)
	}

	// Create and push a new branch succeeds.
	if r := callTool(t, reg, "git_branch", map[string]any{"repository": "api", "name": "feat/new-endpoint", "create": true}); r.IsError {
		t.Fatalf("git_branch create: %v", r)
	}
	if r := callTool(t, reg, "write_file", map[string]any{"path": "api/new.txt", "content": "hi\n"}); r.IsError {
		t.Fatalf("write_file new.txt: %v", r)
	}
	if r := callTool(t, reg, "git_commit", map[string]any{"repository": "api", "message": "add new.txt"}); r.IsError {
		t.Fatalf("git_commit new.txt: %v", r)
	}
	if r := callTool(t, reg, "git_push", map[string]any{"repository": "api", "branch": "feat/new-endpoint"}); r.IsError {
		t.Fatalf("git_push new branch: %v", r)
	}

	// Non-fast-forward push returns tool error telling agent to fetch & reconcile.
	p.pushExternalCommit("acme/api", "feat/new-endpoint", "conflict.txt", "upstream\n")
	if r := callTool(t, reg, "write_file", map[string]any{"path": "api/local.txt", "content": "local\n"}); r.IsError {
		t.Fatal(r)
	}
	if r := callTool(t, reg, "git_commit", map[string]any{"repository": "api", "message": "local commit"}); r.IsError {
		t.Fatal(r)
	}
	if r := callTool(t, reg, "git_push", map[string]any{"repository": "api", "branch": "feat/new-endpoint"}); !r.IsError || !strings.Contains(strings.ToLower(r.Content[0].Text), "non-fast-forward") {
		t.Fatalf("expected non-fast-forward error, got %+v", r)
	}

	// Empty repo commit + push to unborn main succeeds.
	if r := callTool(t, reg, "write_file", map[string]any{"path": "empty/hello.txt", "content": "first\n"}); r.IsError {
		t.Fatal(r)
	}
	if r := callTool(t, reg, "git_commit", map[string]any{"repository": "empty", "message": "initial commit"}); r.IsError {
		t.Fatalf("empty repo commit: %v", r)
	}
	if r := callTool(t, reg, "git_push", map[string]any{"repository": "empty"}); r.IsError {
		t.Fatalf("empty repo push: %v", r)
	}

	// Token scan: token and its Basic base64 form must NEVER appear in workspace or .git/config (§6 case 13).
	basicB64 := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	_ = filepath.WalkDir(runDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		if bytes.Contains(data, []byte(token)) || bytes.Contains(data, []byte(basicB64)) {
			t.Errorf("session token leaked into file %s", path)
		}
		return nil
	})

	// Cleanup removes runDir and privateDir without deleting parentSessionDir (§6 case 16).
	mgr.Cleanup()
	if _, err := os.Stat(runDir); !os.IsNotExist(err) {
		t.Errorf("runDir still exists after Cleanup: %v", err)
	}
	if _, err := os.Stat(privDir); !os.IsNotExist(err) {
		t.Errorf("privateDir still exists after Cleanup: %v", err)
	}
	if _, err := os.Stat(parentSessionDir); err != nil {
		t.Errorf("parentSessionDir was unexpectedly removed: %v", err)
	}
}

func TestAllowWorkflowsWhenEnabled(t *testing.T) {
	bin := buildNormaBinary(t)
	token := "tok-wf-allow"
	p := newStubGitProxy(t, "gitc_wf", token)
	p.createRepo("acme/api", false, map[string]map[string]string{"main": {"README.md": "hi\n"}})

	runDir := filepath.Join(t.TempDir(), "run-wf")
	cfg := baseGitConfig(p, contracts.SFGitRepository{
		ID:             "repo_1",
		ConnectionID:   "gitc_wf",
		Host:           "github.com",
		FullName:       "acme/api",
		CloneURL:       p.cloneURL("acme/api"),
		APIBaseURL:     p.proxyBaseURL() + "/gitapi-gitc_wf",
		DefaultBranch:  "main",
		Ref:            "main",
		Access:         "write",
		AllowWorkflows: true,
		CheckoutDir:    "api",
	})
	opts := gitops.DefaultOptions()
	opts.CredentialHelperCmd = bin + " git-credential-helper"
	mgr, err := gitops.CheckoutAll(context.Background(), runDir, cfg, token, opts, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Cleanup()

	reg := tool.NewRegistry(append(sandbox.ConfinedTools(runDir), gitops.Tools(mgr)...)...)
	if r := callTool(t, reg, "write_file", map[string]any{"path": "api/.github/workflows/ci.yml", "content": "name: ci\n"}); r.IsError {
		t.Fatal(r)
	}
	if r := callTool(t, reg, "git_commit", map[string]any{"repository": "api", "message": "allow workflow"}); r.IsError {
		t.Fatalf("expected workflow commit to succeed when allow_workflows=true: %v", r)
	}
	if r := callTool(t, reg, "git_push", map[string]any{"repository": "api"}); r.IsError {
		t.Fatalf("expected workflow push to succeed when allow_workflows=true: %v", r)
	}
}

func TestCheckoutErrorsRetriesSizeTimeoutAndCancel(t *testing.T) {
	bin := buildNormaBinary(t)
	token := "tok-err-1"
	p := newStubGitProxy(t, "gitc_err", token)
	p.createRepo("acme/api", false, map[string]map[string]string{"main": {"a.txt": "ok\n"}})
	p.createRepo("acme/big", false, map[string]map[string]string{"main": {"big.bin": strings.Repeat("A", 2*1024*1024)}})

	mkRepo := func(name, branch string) contracts.SFGitRepository {
		return contracts.SFGitRepository{
			ID: "repo_" + name, ConnectionID: "gitc_err", Host: "github.com",
			FullName: name, CloneURL: p.cloneURL(name),
			APIBaseURL:    p.proxyBaseURL() + "/gitapi-gitc_err",
			DefaultBranch: "main", Ref: branch, Access: "read", CheckoutDir: "r",
		}
	}
	opts := gitops.DefaultOptions()
	opts.CredentialHelperCmd = bin + " git-credential-helper"

	// 401 -> expected message, no retry.
	p.setStatus("acme/api", http.StatusUnauthorized)
	d := filepath.Join(t.TempDir(), "r401")
	if _, err := gitops.CheckoutAll(context.Background(), d, baseGitConfig(p, mkRepo("acme/api", "main")), token, opts, nil); err == nil || !strings.Contains(err.Error(), "authentication to the gateway failed") {
		t.Errorf("401 err = %v", err)
	}
	if _, err := os.Stat(d); !os.IsNotExist(err) {
		t.Errorf("expected cleanup on 401 failure")
	}

	// 403 -> expected message.
	p.setStatus("acme/api", http.StatusForbidden)
	if _, err := gitops.CheckoutAll(context.Background(), filepath.Join(t.TempDir(), "r403"), baseGitConfig(p, mkRepo("acme/api", "main")), token, opts, nil); err == nil || !strings.Contains(err.Error(), "access denied by the gateway") {
		t.Errorf("403 err = %v", err)
	}

	// 404 -> expected message.
	p.setStatus("acme/api", http.StatusNotFound)
	if _, err := gitops.CheckoutAll(context.Background(), filepath.Join(t.TempDir(), "r404"), baseGitConfig(p, mkRepo("acme/api", "main")), token, opts, nil); err == nil || !strings.Contains(err.Error(), "repository not found") {
		t.Errorf("404 err = %v", err)
	}

	// Missing branch on non-empty repo -> fails (never falls back).
	p.setStatus("acme/api")
	if _, err := gitops.CheckoutAll(context.Background(), filepath.Join(t.TempDir(), "rmiss"), baseGitConfig(p, mkRepo("acme/api", "does-not-exist")), token, opts, nil); err == nil {
		t.Errorf("expected error for missing branch on non-empty repo")
	}

	// Transient 502 retried once and succeeds.
	p.setStatus("acme/api", http.StatusBadGateway)
	mgr502, err := gitops.CheckoutAll(context.Background(), filepath.Join(t.TempDir(), "r502"), baseGitConfig(p, mkRepo("acme/api", "main")), token, opts, nil)
	if err != nil {
		t.Fatalf("expected 502 single retry to succeed, got %v", err)
	}
	mgr502.Cleanup()

	// Size limit -> fails with checkout limit error and cleans up.
	smallOpts := opts
	smallOpts.MaxRepoMB = 1
	smallOpts.DiskPollInterval = 50 * time.Millisecond
	dSize := filepath.Join(t.TempDir(), "rsize")
	if _, err := gitops.CheckoutAll(context.Background(), dSize, baseGitConfig(p, mkRepo("acme/big", "main")), token, smallOpts, nil); err == nil || !strings.Contains(err.Error(), "exceeds the 1 MiB checkout limit") {
		t.Errorf("size limit err = %v", err)
	}

	// Timeout -> fails with timed out error.
	p.setDelay("acme/api", 2*time.Second)
	toOpts := opts
	toOpts.CloneTimeout = 250 * time.Millisecond
	if _, err := gitops.CheckoutAll(context.Background(), filepath.Join(t.TempDir(), "rto"), baseGitConfig(p, mkRepo("acme/api", "main")), token, toOpts, nil); err == nil || !strings.Contains(err.Error(), "checkout timed out") {
		t.Errorf("timeout err = %v", err)
	}

	// Cancellation during clone kills process group and cleans up.
	cctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	dCancel := filepath.Join(t.TempDir(), "rcancel")
	if _, err := gitops.CheckoutAll(cctx, dCancel, baseGitConfig(p, mkRepo("acme/api", "main")), token, opts, nil); err == nil {
		t.Error("expected error on cancelled clone")
	}
	if _, err := os.Stat(dCancel); !os.IsNotExist(err) {
		t.Error("expected cleanup after cancelled clone")
	}
	p.setDelay("acme/api", 0)
}

func TestConcurrentRunsTokenIsolation(t *testing.T) {
	bin := buildNormaBinary(t)
	tok1, tok2 := "tok-concurrent-alpha", "tok-concurrent-beta"
	p := newStubGitProxy(t, "gitc_conc", tok1, tok2)
	p.createRepo("acme/repo1", false, map[string]map[string]string{"main": {"a.txt": "1\n"}})
	p.createRepo("acme/repo2", false, map[string]map[string]string{"main": {"b.txt": "2\n"}})

	opts := gitops.DefaultOptions()
	opts.CredentialHelperCmd = bin + " git-credential-helper"

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		cfg := baseGitConfig(p, contracts.SFGitRepository{
			ID: "r1", ConnectionID: "gitc_conc", Host: "github.com",
			FullName: "acme/repo1", CloneURL: p.cloneURL("acme/repo1"),
			APIBaseURL:    p.proxyBaseURL() + "/gitapi-gitc_conc",
			DefaultBranch: "main", Ref: "main", Access: "read", CheckoutDir: "repo1",
		})
		mgr, err := gitops.CheckoutAll(context.Background(), filepath.Join(t.TempDir(), "run1"), cfg, tok1, opts, nil)
		if err != nil {
			t.Errorf("run1 checkout failed: %v", err)
			return
		}
		mgr.Cleanup()
	}()
	go func() {
		defer wg.Done()
		cfg := baseGitConfig(p, contracts.SFGitRepository{
			ID: "r2", ConnectionID: "gitc_conc", Host: "github.com",
			FullName: "acme/repo2", CloneURL: p.cloneURL("acme/repo2"),
			APIBaseURL:    p.proxyBaseURL() + "/gitapi-gitc_conc",
			DefaultBranch: "main", Ref: "main", Access: "read", CheckoutDir: "repo2",
		})
		mgr, err := gitops.CheckoutAll(context.Background(), filepath.Join(t.TempDir(), "run2"), cfg, tok2, opts, nil)
		if err != nil {
			t.Errorf("run2 checkout failed: %v", err)
			return
		}
		mgr.Cleanup()
	}()
	wg.Wait()

	for _, req := range p.recorded() {
		if req.Token == "" {
			continue
		}
		if strings.Contains(req.Path, "acme/repo1") && req.Token != tok1 {
			t.Errorf("repo1 received wrong token %q", req.Token)
		}
		if strings.Contains(req.Path, "acme/repo2") && req.Token != tok2 {
			t.Errorf("repo2 received wrong token %q", req.Token)
		}
	}
}

func TestRedactionOfTokensAndGitHubPrefixes(t *testing.T) {
	tok := "eddsa-session-secret-token"
	b64 := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok))
	sample := "Authorization: Basic " + b64 + " raw=" + tok + " ghs_1234567890abcdef github_pat_xyz987654"
	redacted := observability.RedactOutput(sample, tok)
	for _, leak := range []string{tok, b64, "ghs_1234567890abcdef", "github_pat_xyz987654"} {
		if strings.Contains(redacted, leak) {
			t.Errorf("secret %q leaked in %q", leak, redacted)
		}
	}
}

func TestReviewFixes_DotGitSwitchFetchWorkflowsCleanupAndDiffBounds(t *testing.T) {
	// 1. Case-insensitive .git checkout_dir rejection.
	for _, dir := range []string{".git", ".GIT", ".Git"} {
		if err := contracts.ValidateCheckoutDir(dir); err == nil {
			t.Errorf("expected ValidateCheckoutDir(%q) to fail", dir)
		}
	}

	bin := buildNormaBinary(t)
	tok := "tok-review-fixes"
	p := newStubGitProxy(t, "gitc_rev", tok)
	p.createRepo("acme/rev", false, map[string]map[string]string{
		"main": {
			"README.md":                "# original\n",
			".github/workflows/ci.yml": "name: ci\n",
		},
	})

	opts := gitops.DefaultOptions()
	opts.CredentialHelperCmd = bin + " git-credential-helper"

	// 2. Early CheckoutAll failure (invalid branch failing git check-ref-format) removes runDir.
	earlyRunDir := filepath.Join(t.TempDir(), "early-fail-run")
	badBranchCfg := baseGitConfig(p, contracts.SFGitRepository{
		ID: "r_bad", ConnectionID: "gitc_rev", Host: "github.com",
		FullName: "acme/rev", CloneURL: p.cloneURL("acme/rev"),
		APIBaseURL:    p.proxyBaseURL() + "/gitapi-gitc_rev",
		DefaultBranch: "bad..branch", Ref: "bad..branch", Access: "write", CheckoutDir: "rev",
	})
	if _, err := gitops.CheckoutAll(context.Background(), earlyRunDir, badBranchCfg, tok, opts, nil); err == nil {
		t.Fatal("expected CheckoutAll to fail on invalid branch name")
	}
	if _, err := os.Stat(earlyRunDir); !os.IsNotExist(err) {
		t.Fatalf("expected early failed CheckoutAll to clean up runDir %s", earlyRunDir)
	}

	// Normal checkout for tool tests.
	runDir := filepath.Join(t.TempDir(), "rev-run")
	cfg := baseGitConfig(p, contracts.SFGitRepository{
		ID: "r_rev", ConnectionID: "gitc_rev", Host: "github.com",
		FullName: "acme/rev", CloneURL: p.cloneURL("acme/rev"),
		APIBaseURL:    p.proxyBaseURL() + "/gitapi-gitc_rev",
		DefaultBranch: "main", Ref: "main", Access: "write", AllowWorkflows: false, CheckoutDir: "rev",
	})
	mgr, err := gitops.CheckoutAll(context.Background(), runDir, cfg, tok, opts, nil)
	if err != nil {
		t.Fatalf("CheckoutAll: %v", err)
	}
	defer mgr.Cleanup()

	reg := tool.NewRegistry(gitops.Tools(mgr)...)
	repoDir := filepath.Join(runDir, "rev")

	// 3. git_branch uses `git switch` so a missing branch matching a tracked file fails and preserves local edits.
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# dirty edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	brRes := callTool(t, reg, "git_branch", map[string]any{"repository": "rev", "name": "README.md"})
	if !brRes.IsError {
		t.Fatalf("expected git_branch on non-existent branch named README.md to fail, got: %s", brRes.Content[0].Text)
	}
	content, err := os.ReadFile(filepath.Join(repoDir, "README.md"))
	if err != nil || string(content) != "# dirty edit\n" {
		t.Fatalf("local edit to README.md was clobbered: %q (err=%v)", string(content), err)
	}

	// 4. git_diff bounds subprocess output cleanly and appends truncation notice for >32 KiB diffs.
	big := strings.Repeat("0123456789abcdef0123456789abcdef\n", 2000) // ~66 KiB
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	diffRes := callTool(t, reg, "git_diff", map[string]any{"repository": "rev"})
	if diffRes.IsError || !strings.Contains(diffRes.Content[0].Text, "diff truncated at 32 KiB") {
		t.Fatalf("expected truncated diff notice, got isErr=%v len=%d", diffRes.IsError, len(diffRes.Content[0].Text))
	}
	// Restore README.md cleanly.
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# original\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 5. Non-ASCII workflow path is caught by --no-renames -z on git_commit.
	if err := os.WriteFile(filepath.Join(repoDir, ".github", "workflows", "ci-é.yml"), []byte("name: utf8\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wfCommit := callTool(t, reg, "git_commit", map[string]any{"repository": "rev", "message": "add non-ascii workflow"})
	if !wfCommit.IsError || !strings.Contains(wfCommit.Content[0].Text, gitops.WorkflowsDisallowedMessage) {
		t.Fatalf("expected non-ASCII workflow commit refusal, got: %s", wfCommit.Content[0].Text)
	}
	_ = os.Remove(filepath.Join(repoDir, ".github", "workflows", "ci-é.yml"))

	// 6. Renaming a workflow file out of .github/workflows/ is caught by --no-renames -z.
	if err := os.Rename(filepath.Join(repoDir, ".github", "workflows", "ci.yml"), filepath.Join(repoDir, "moved-ci.yml")); err != nil {
		t.Fatal(err)
	}
	renCommit := callTool(t, reg, "git_commit", map[string]any{"repository": "rev", "message": "rename workflow"})
	if !renCommit.IsError || !strings.Contains(renCommit.Content[0].Text, gitops.WorkflowsDisallowedMessage) {
		t.Fatalf("expected renamed workflow commit refusal, got: %s", renCommit.Content[0].Text)
	}
	// Restore ci.yml and remove moved-ci.yml cleanly.
	_ = os.Rename(filepath.Join(repoDir, "moved-ci.yml"), filepath.Join(repoDir, ".github", "workflows", "ci.yml"))
	_ = exec.Command("git", "-C", repoDir, "reset", "--hard", "HEAD").Run()

	// 7. git_fetch with branch omitted updates refs/remotes/origin/main so git_status reflects behind 1.
	p.pushExternalCommit("acme/rev", "main", "upstream.txt", "from upstream\n")
	fetchRes := callTool(t, reg, "git_fetch", map[string]any{"repository": "rev"})
	if fetchRes.IsError {
		t.Fatalf("git_fetch failed: %s", fetchRes.Content[0].Text)
	}
	statusRes := callTool(t, reg, "git_status", map[string]any{"repository": "rev"})
	if statusRes.IsError || !strings.Contains(statusRes.Content[0].Text, "behind 1") {
		t.Fatalf("expected git_status to show 'behind 1' after default git_fetch, got: %s", statusRes.Content[0].Text)
	}

	// 8. git_push fails closed if workflow diff inspection fails (e.g., corrupted/missing InitialSHA).
	checked, err := mgr.ResolveRepo("rev")
	if err != nil {
		t.Fatal(err)
	}
	checked.InitialSHA = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	pushRes := callTool(t, reg, "git_push", map[string]any{"repository": "rev"})
	if !pushRes.IsError || !strings.Contains(pushRes.Content[0].Text, "Error verifying workflow policy before push") {
		t.Fatalf("expected fail-closed workflow inspection error on git_push, got: %s", pushRes.Content[0].Text)
	}
}
