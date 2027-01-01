package gitops_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/contracts"
	"github.com/Autumn-27/norma/gitops"
	"github.com/Autumn-27/norma/sandbox"
	"github.com/Autumn-27/norma/tool"
)

func TestCheckoutErrorsMappedWithoutRawGitOutput(t *testing.T) {
	bin := buildNormaBinary(t)
	token := "tok-map-secret-xyz"
	p := newStubGitProxy(t, "gitc_map", token)
	p.createRepo("acme/api", false, map[string]map[string]string{"main": {"a.txt": "ok\n"}})

	mkRepo := func(branch string) contracts.SFGitRepository {
		return contracts.SFGitRepository{
			ID: "repo_api", ConnectionID: "gitc_map", Host: "github.com",
			FullName: "acme/api", CloneURL: p.cloneURL("acme/api"),
			APIBaseURL:    p.proxyBaseURL() + "/gitapi-gitc_map",
			DefaultBranch: "main", Ref: branch, Access: "read", CheckoutDir: "r",
		}
	}
	opts := gitops.DefaultOptions()
	opts.CredentialHelperCmd = bin + " git-credential-helper"

	var logBuf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	assertMapped := func(t *testing.T, err error, want string, rawNeedles ...string) {
		t.Helper()
		if err == nil {
			t.Fatal("expected checkout error")
		}
		msg := err.Error()
		if !strings.HasPrefix(msg, "git_checkout_failed:") {
			t.Fatalf("error %q must keep git_checkout_failed prefix", msg)
		}
		if !strings.Contains(msg, want) {
			t.Fatalf("error %q, want mapped reason %q", msg, want)
		}
		for _, needle := range rawNeedles {
			if needle != "" && strings.Contains(strings.ToLower(msg), strings.ToLower(needle)) {
				t.Fatalf("user-facing error leaked raw git output %q: %s", needle, msg)
			}
		}
		if strings.Contains(msg, token) {
			t.Fatalf("session token leaked in user-facing error: %s", msg)
		}
	}

	p.setStatus("acme/api", http.StatusUnauthorized)
	_, err := gitops.CheckoutAll(context.Background(), filepath.Join(t.TempDir(), "r401"), baseGitConfig(p, mkRepo("main")), token, opts, nil)
	assertMapped(t, err, "auth failed", "fatal:", "authentication failed", "401")

	p.setStatus("acme/api", http.StatusForbidden)
	_, err = gitops.CheckoutAll(context.Background(), filepath.Join(t.TempDir(), "r403"), baseGitConfig(p, mkRepo("main")), token, opts, nil)
	assertMapped(t, err, "auth failed", "fatal:", "403")

	p.setStatus("acme/api", http.StatusNotFound)
	_, err = gitops.CheckoutAll(context.Background(), filepath.Join(t.TempDir(), "r404"), baseGitConfig(p, mkRepo("main")), token, opts, nil)
	assertMapped(t, err, "repository not found", "fatal:", "404")

	p.setStatus("acme/api")
	_, err = gitops.CheckoutAll(context.Background(), filepath.Join(t.TempDir(), "rmiss"), baseGitConfig(p, mkRepo("does-not-exist")), token, opts, nil)
	assertMapped(t, err, "ref not found", "fatal:", "remote branch")

	p.setDelay("acme/api", 2*time.Second)
	toOpts := opts
	toOpts.CloneTimeout = 250 * time.Millisecond
	_, err = gitops.CheckoutAll(context.Background(), filepath.Join(t.TempDir(), "rto"), baseGitConfig(p, mkRepo("main")), token, toOpts, nil)
	assertMapped(t, err, "timeout")
	p.setDelay("acme/api", 0)

	p.setStatus("acme/api",
		http.StatusBadGateway, http.StatusBadGateway, http.StatusBadGateway,
		http.StatusBadGateway, http.StatusBadGateway, http.StatusBadGateway,
		http.StatusBadGateway, http.StatusBadGateway,
	)
	_, err = gitops.CheckoutAll(context.Background(), filepath.Join(t.TempDir(), "r502"), baseGitConfig(p, mkRepo("main")), token, opts, nil)
	assertMapped(t, err, "network or proxy error", "fatal:", "502")

	logs := logBuf.String()
	if logs == "" {
		t.Fatal("expected redacted raw clone output in logs")
	}
	if strings.Contains(logs, token) {
		t.Fatalf("session token leaked in logs: %s", logs)
	}
}

func TestReadOnlyHookRemovedAndEnforcementDocumented(t *testing.T) {
	bin := buildNormaBinary(t)
	token := "tok-hook-removed"
	p := newStubGitProxy(t, "gitc_hook", token)
	p.createRepo("acme/docs", true, map[string]map[string]string{"main": {"GUIDE.md": "docs\n"}})

	runDir := filepath.Join(t.TempDir(), "run-hook")
	opts := gitops.DefaultOptions()
	opts.CredentialHelperCmd = bin + " git-credential-helper"
	mgr, err := gitops.CheckoutAll(context.Background(), runDir, baseGitConfig(p, contracts.SFGitRepository{
		ID: "repo_docs", ConnectionID: "gitc_hook", Host: "github.com",
		FullName: "acme/docs", CloneURL: p.cloneURL("acme/docs"),
		APIBaseURL:    p.proxyBaseURL() + "/gitapi-gitc_hook",
		DefaultBranch: "main", Ref: "main", Access: "read", CheckoutDir: "docs",
	}), token, opts, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Cleanup()

	hook := filepath.Join(mgr.PrivateDir(), "hooks", "docs", "pre-push")
	if _, err := os.Stat(hook); err == nil {
		t.Fatal("dead pre-push hook should not be installed; harness git disables hooks")
	}

	pushURL := exec.Command("git", "-C", filepath.Join(runDir, "docs"), "config", "--local", "--get", "remote.origin.pushurl")
	out, err := pushURL.CombinedOutput()
	if err != nil {
		t.Fatalf("read pushurl: %v %s", err, out)
	}
	if strings.TrimSpace(string(out)) != "disabled://read-only" {
		t.Fatalf("pushurl = %q, want disabled://read-only", strings.TrimSpace(string(out)))
	}

	docs, err := os.ReadFile(filepath.Join("..", "docs", "git-repositories.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(docs)
	for _, want := range []string{
		"`git_*` tool access checks",
		"FileWritePolicy",
		"disabled://read-only",
		"proxy",
		"native Bash is refused",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("docs should describe enforcement location %q", want)
		}
	}
	if strings.Contains(text, "install a harness-owned `pre-push` hook") {
		t.Error("docs still claim a pre-push hook is installed")
	}
}

func TestNativeToolsHonorReadOnlyAndDotGitGuards(t *testing.T) {
	bin := buildNormaBinary(t)
	token := "tok-native-guard"
	p := newStubGitProxy(t, "gitc_nat", token)
	p.createRepo("acme/api", false, map[string]map[string]string{"main": {"README.md": "hello api\n"}})
	p.createRepo("acme/docs", true, map[string]map[string]string{"main": {"GUIDE.md": "read only docs\n"}})

	runDir := filepath.Join(t.TempDir(), "run-native")
	opts := gitops.DefaultOptions()
	opts.CredentialHelperCmd = bin + " git-credential-helper"
	mgr, err := gitops.CheckoutAll(context.Background(), runDir, baseGitConfig(p,
		contracts.SFGitRepository{
			ID: "repo_api", ConnectionID: "gitc_nat", Host: "github.com",
			FullName: "acme/api", CloneURL: p.cloneURL("acme/api"),
			APIBaseURL:    p.proxyBaseURL() + "/gitapi-gitc_nat",
			DefaultBranch: "main", Ref: "main", Access: "write", CheckoutDir: "api",
		},
		contracts.SFGitRepository{
			ID: "repo_docs", ConnectionID: "gitc_nat", Host: "github.com",
			FullName: "acme/docs", CloneURL: p.cloneURL("acme/docs"),
			APIBaseURL:    p.proxyBaseURL() + "/gitapi-gitc_nat",
			DefaultBranch: "main", Ref: "main", Access: "read", CheckoutDir: "docs",
		},
	), token, opts, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Cleanup()

	if err := os.WriteFile(filepath.Join(runDir, "workspace.txt"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "docs", "GUIDE.md"), filepath.Join(runDir, "api", "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "docs", "dangling.txt"), filepath.Join(runDir, "api", "dangling")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "docs"), filepath.Join(runDir, "api", "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("docs", "GUIDE.md"), filepath.Join(runDir, "root-alias")); err != nil {
		t.Fatal(err)
	}

	if err := mgr.EnableNativeToolGuard(); err != nil {
		t.Fatalf("EnableNativeToolGuard: %v", err)
	}
	gitfileInfo, err := os.Stat(filepath.Join(runDir, "api", ".git"))
	if err != nil {
		t.Fatal(err)
	}
	if gitfileInfo.Mode().Perm() != 0o400 {
		t.Fatalf("checkout gitfile mode = %o, want 0400", gitfileInfo.Mode().Perm())
	}

	reg := tool.NewRegistry(append(
		sandbox.NativeToolsForGitRun(runDir, sandbox.FileWritePolicy{
			BlockDotGit:  true,
			ReadOnlyDirs: mgr.ReadOnlyDirs(),
		}, sandbox.FSGuard{ConfigPath: mgr.NativeGuard().ConfigPath, BinDir: mgr.NativeGuard().BinDir, TmpDir: mgr.NativeGuard().TmpDir}),
		gitops.Tools(mgr)...,
	)...)

	call := func(name string, args map[string]any) tool.Result {
		t.Helper()
		ct, ok := reg.Get(name)
		if !ok {
			t.Fatalf("tool %q not registered", name)
		}
		raw, _ := json.Marshal(args)
		res, err := ct.Call(context.Background(), raw, &tool.ToolContext{WorkingDir: runDir})
		if err != nil {
			t.Fatalf("tool %s error: %v", name, err)
		}
		return res
	}

	if r := call("Write", map[string]any{"file_path": "docs/GUIDE.md", "content": "hack"}); !r.IsError {
		t.Fatal("native Write into read-only checkout must fail")
	}
	if r := call("Write", map[string]any{"file_path": "api/.git", "content": "hack"}); !r.IsError {
		t.Fatal("native Write into .git must fail")
	}
	if r := call("Write", map[string]any{"file_path": "api/alias", "content": "hack"}); !r.IsError {
		t.Fatal("native Write through a symlink into a read-only checkout must fail")
	}
	gotAlias, err := os.ReadFile(filepath.Join(runDir, "docs", "GUIDE.md"))
	if err != nil || string(gotAlias) != "read only docs\n" {
		t.Fatalf("symlink write mutated read-only file: %q err=%v", gotAlias, err)
	}
	if r := call("Write", map[string]any{"file_path": "api/dangling", "content": "hack"}); !r.IsError {
		t.Fatal("native Write through a dangling symlink into a read-only checkout must fail")
	}
	if _, err := os.Stat(filepath.Join(runDir, "docs", "dangling.txt")); !os.IsNotExist(err) {
		t.Fatal("dangling symlink write created a read-only file")
	}
	if r := call("Write", map[string]any{"file_path": "api/link/new/sub/file.txt", "content": "hack"}); !r.IsError {
		t.Fatal("native Write through a directory symlink into a read-only checkout must fail")
	}
	if _, err := os.Stat(filepath.Join(runDir, "docs", "new", "sub", "file.txt")); !os.IsNotExist(err) {
		t.Fatal("nested symlink write created a read-only file")
	}
	if r := call("Write", map[string]any{"file_path": "api/README.md", "content": "fixed\n"}); r.IsError {
		t.Fatalf("native Write into write checkout should succeed: %v", r)
	}

	if runtime.GOOS != "linux" {
		refused := call("Bash", map[string]any{"command": "printf hack > docs/GUIDE.md"})
		if !refused.IsError {
			t.Fatal("native Bash must be refused when the filesystem guard cannot enforce")
		}
		got, err := os.ReadFile(filepath.Join(runDir, "docs", "GUIDE.md"))
		if err != nil || string(got) != "read only docs\n" {
			t.Fatalf("read-only file mutated: %q err=%v", got, err)
		}
	} else if r := call("Bash", map[string]any{"command": "true"}); r.IsError {
		refused := call("Bash", map[string]any{"command": "printf hack > docs/GUIDE.md"})
		if !refused.IsError {
			t.Fatal("native Bash must be refused when the filesystem guard cannot enforce")
		}
		got, err := os.ReadFile(filepath.Join(runDir, "docs", "GUIDE.md"))
		if err != nil || string(got) != "read only docs\n" {
			t.Fatalf("read-only file mutated: %q err=%v", got, err)
		}
	} else {
		if r := call("Bash", map[string]any{"command": "git -C docs status --short && git -C api status --short"}); r.IsError {
			t.Fatalf("native Bash git status should succeed: %+v", r)
		}
		if r := call("Bash", map[string]any{"command": "printf 'hello api\\nfrom bash\\n' > api/README.md"}); r.IsError {
			t.Fatalf("native Bash write into write checkout should succeed: %+v", r)
		}
		if r := call("Bash", map[string]any{"command": "cat workspace.txt"}); r.IsError {
			t.Fatalf("native Bash should run when the workspace root contains a regular file: %+v", r)
		}
		if unshareUserMountAvailable() {
			if r := call("Bash", map[string]any{"command": "printf hi > notes.txt && cat notes.txt"}); r.IsError {
				t.Fatalf("native Bash workspace-root write should succeed when read-only mounts are available: %+v", r)
			}
			gitfileWrite := call("Bash", map[string]any{"command": "printf broken > api/.git"})
			if !gitfileWrite.IsError {
				t.Fatal("native Bash write into a checkout gitfile must fail")
			}
			gitfile, err := os.ReadFile(filepath.Join(runDir, "api", ".git"))
			if err != nil || !strings.HasPrefix(string(gitfile), "gitdir:") {
				t.Fatalf("checkout gitfile mutated: %q err=%v", gitfile, err)
			}
		}

		bashWriteRO := call("Bash", map[string]any{"command": "printf hack > docs/GUIDE.md"})
		if !bashWriteRO.IsError {
			t.Fatalf("native Bash write into read-only checkout should fail, got %+v", bashWriteRO)
		}
		got, err := os.ReadFile(filepath.Join(runDir, "docs", "GUIDE.md"))
		if err != nil || string(got) != "read only docs\n" {
			t.Fatalf("read-only file mutated: %q err=%v", got, err)
		}

		gitDir := mgr.GitDir("api")
		if gitDir == "" {
			t.Fatal("expected relocated git dir for write repo")
		}
		bashWriteGit := call("Bash", map[string]any{"command": "printf hack > " + gitDir + "/config"})
		if !bashWriteGit.IsError {
			t.Fatalf("native Bash write into relocated .git internals should fail, got %+v", bashWriteGit)
		}
		cfg, err := os.ReadFile(filepath.Join(gitDir, "config"))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(cfg, []byte("hack")) && !bytes.Contains(cfg, []byte("[core]")) {
			t.Fatalf("git config was overwritten: %s", cfg)
		}

		commit := call("Bash", map[string]any{"command": "git -C docs add GUIDE.md && git -C docs commit -m nope"})
		if !commit.IsError {
			t.Fatal("native Bash git commit in a read-only checkout must fail")
		}
		bypass := call("Bash", map[string]any{"command": "git -c color.ui=false -C docs add GUIDE.md"})
		if !bypass.IsError {
			t.Fatal("native Bash git -c ... -C read-only add must fail")
		}
		workTree := call("Bash", map[string]any{"command": "git --work-tree docs add GUIDE.md"})
		if !workTree.IsError {
			t.Fatal("native Bash git --work-tree read-only add must fail")
		}
		gitDirBypass := call("Bash", map[string]any{"command": "git --git-dir " + mgr.GitDir("docs") + " --work-tree docs add GUIDE.md"})
		if !gitDirBypass.IsError {
			t.Fatal("native Bash git --git-dir read-only add must fail")
		}
		cwdWorkTree := call("Bash", map[string]any{"command": "git -C docs --work-tree . add GUIDE.md"})
		if !cwdWorkTree.IsError {
			t.Fatal("native Bash git -C docs --work-tree . add must fail")
		}
		relGitDir := call("Bash", map[string]any{"command": "git -C docs --git-dir .git add GUIDE.md"})
		if !relGitDir.IsError {
			t.Fatal("native Bash git -C docs --git-dir .git add must fail")
		}
		rootAlias := call("Bash", map[string]any{"command": "printf hack > root-alias"})
		if !rootAlias.IsError {
			t.Fatal("native Bash write through a workspace-root symlink into a read-only file must fail")
		}
		gotRoot, err := os.ReadFile(filepath.Join(runDir, "docs", "GUIDE.md"))
		if err != nil || string(gotRoot) != "read only docs\n" {
			t.Fatalf("workspace-root symlink write mutated read-only file: %q err=%v", gotRoot, err)
		}
		push := call("Bash", map[string]any{"command": "git -C docs push origin HEAD"})
		if !push.IsError {
			t.Fatal("native Bash git push in a read-only checkout must fail")
		}
	}
	head := exec.Command("git", "--git-dir", mgr.GitDir("docs"), "rev-parse", "HEAD")
	headOut, err := head.CombinedOutput()
	if err != nil {
		t.Fatalf("rev-parse read-only HEAD: %v %s", err, headOut)
	}

	if r := call("git_commit", map[string]any{"repository": "api", "message": "fix typo"}); r.IsError {
		t.Fatalf("git_commit tool should still work on write repo: %v", r)
	}
	if r := call("git_push", map[string]any{"repository": "api"}); r.IsError {
		t.Fatalf("git_push tool should still work on write repo: %v", r)
	}
	if r := call("git_fetch", map[string]any{"repository": "docs"}); r.IsError {
		t.Fatalf("git_fetch tool should still work on read-only repo: %v", r)
	}
}

func TestNativeToolsUnchangedWithoutGitPolicy(t *testing.T) {
	dir := t.TempDir()
	reg := tool.NewRegistry(tool.DefaultTools()...)
	raw, _ := json.Marshal(map[string]any{"file_path": "note.txt", "content": "hello\n"})
	ct, ok := reg.Get("Write")
	if !ok {
		t.Fatal("Write missing")
	}
	res, err := ct.Call(context.Background(), raw, &tool.ToolContext{WorkingDir: dir})
	if err != nil || res.IsError {
		t.Fatalf("native Write without git policy should succeed: %+v %v", res, err)
	}
}

func unshareUserMountAvailable() bool {
	cmd := exec.Command("unshare", "--user", "--map-root-user", "--mount", "--propagation", "unchanged", "/bin/true")
	return cmd.Run() == nil
}
