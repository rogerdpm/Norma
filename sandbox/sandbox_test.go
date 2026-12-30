package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/contracts"
	"github.com/Autumn-27/norma/tool"
)

func TestWorkspaceManagerAndPathConfinement(t *testing.T) {
	root := t.TempDir()
	wm, err := NewWorkspaceManager(root, nil)
	if err != nil {
		t.Fatalf("NewWorkspaceManager: %v", err)
	}
	dir, err := wm.RootFor("tenant-a", "sess-1", "run-1")
	if err != nil {
		t.Fatalf("RootFor: %v", err)
	}
	if !strings.HasSuffix(dir, filepath.Join("tenant-a", "sess-1", "run-1")) {
		t.Fatalf("unexpected dir: %s", dir)
	}

	// Reject traversal segments.
	if _, err := wm.RootFor("..", "s", "r"); !errors.Is(err, ErrSandboxPath) {
		t.Errorf("expected ErrSandboxPath for .., got %v", err)
	}
	// Reject case-equivalent alias collision.
	if _, err := wm.RootFor("Tenant-A", "sess-2", "run-2"); !errors.Is(err, ErrSandboxPath) {
		t.Errorf("expected ErrSandboxPath for case alias, got %v", err)
	}

	// Symlink escape must fail.
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadConfinedFile(dir, "escape.txt", MaxFileBytes); !errors.Is(err, ErrSandboxPath) {
		t.Errorf("expected ErrSandboxPath on symlink read, got %v", err)
	}
	if err := WriteConfinedFile(dir, "../evil.txt", []byte("x")); !errors.Is(err, ErrSandboxPath) {
		t.Errorf("expected ErrSandboxPath on parent write, got %v", err)
	}
}

func TestLocalPathBackendLifecycleAndTimeout(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	b := NewLocalPathBackend(root)
	wm, err := NewWorkspaceManager(root, b)
	if err != nil {
		t.Fatal(err)
	}
	h, err := wm.OpenSandbox(ctx, "t1", "s1", "r1", "")
	if err != nil {
		t.Fatal(err)
	}
	if h.Isolation != contracts.IsolationPath {
		t.Fatalf("isolation = %q", h.Isolation)
	}
	if err := b.WriteFile(ctx, h, "sub/hello.txt", []byte("world")); err != nil {
		t.Fatal(err)
	}
	got, err := b.ReadFile(ctx, h, "sub/hello.txt")
	if err != nil || string(got) != "world" {
		t.Fatalf("ReadFile = %q, %v", string(got), err)
	}
	entries, err := b.ListFiles(ctx, h, ".")
	if err != nil || len(entries) != 1 || entries[0] != "sub/" {
		t.Fatalf("ListFiles = %v, %v", entries, err)
	}

	res, err := b.Exec(ctx, h, []string{"echo", "hi"}, ExecOptions{Timeout: 5 * time.Second})
	if err != nil || res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "hi" {
		t.Fatalf("Exec echo = %+v, %v", res, err)
	}

	res, err = b.Exec(ctx, h, []string{"sleep", "5"}, ExecOptions{Timeout: 100 * time.Millisecond})
	if err != nil || !res.TimedOut || res.ExitCode != -1 {
		t.Fatalf("Exec timeout = %+v, %v", res, err)
	}

	if err := b.Destroy(ctx, h); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ReadFile(ctx, h, "sub/hello.txt"); !errors.Is(err, ErrSandboxDestroyed) {
		t.Errorf("expected ErrSandboxDestroyed, got %v", err)
	}
}

func TestDockerBackendHardenedArgsAndLifecycle(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	var calls [][]string
	d := NewDockerBackend(root, DockerSettingsFromEnv()).WithRunner(func(_ context.Context, _ string, args ...string) (string, string, int, error) {
		calls = append(calls, append([]string(nil), args...))
		if len(args) > 0 && args[0] == "create" {
			return "cid-123\n", "", 0, nil
		}
		if len(args) > 0 && args[0] == "exec" {
			return "ok\n", "", 0, nil
		}
		return "", "", 0, nil
	})
	h, err := d.Provision(ctx, contracts.SandboxSpec{
		SandboxID: "sb-1", TenantID: "t1", SessionID: "s1", RunID: "r1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if h.ContainerID != "cid-123" || h.Isolation != contracts.IsolationContainer {
		t.Fatalf("unexpected handle: %+v", h)
	}
	createCmd := strings.Join(calls[0], " ")
	for _, flag := range []string{"--network none", "--cap-drop ALL", "--security-opt no-new-privileges", "--read-only", "--pids-limit 256", "--workdir /workspace"} {
		if !strings.Contains(createCmd, flag) {
			t.Errorf("docker create missing hardened flag %q in: %s", flag, createCmd)
		}
	}
	res, err := d.Exec(ctx, h, []string{"uname"}, ExecOptions{})
	if err != nil || res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "ok" {
		t.Fatalf("docker exec = %+v, %v", res, err)
	}
	if err := d.Destroy(ctx, h); err != nil {
		t.Fatal(err)
	}
}

func TestConfinedTools(t *testing.T) {
	dir := t.TempDir()
	reg := tool.NewRegistry(ConfinedTools(dir)...)
	ctx := context.Background()
	tc := &tool.ToolContext{WorkingDir: dir}

	run := func(name string, args map[string]any) tool.Result {
		t.Helper()
		raw, _ := json.Marshal(args)
		ct, ok := reg.Get(name)
		if !ok {
			t.Fatalf("missing tool %s", name)
		}
		res, err := ct.Call(ctx, raw, tc)
		if err != nil {
			t.Fatalf("tool %s err: %v", name, err)
		}
		return res
	}

	if r := run("write_file", map[string]any{"path": "a/hello.py", "content": "print('hello')\n"}); r.IsError {
		t.Fatalf("write_file failed: %v", r)
	}
	if r := run("edit_file", map[string]any{"path": "a/hello.py", "old": "hello", "new": "norma"}); r.IsError {
		t.Fatalf("edit_file failed: %v", r)
	}
	r := run("read_file", map[string]any{"path": "a/hello.py"})
	if r.IsError || !strings.Contains(r.Content[0].Text, "norma") {
		t.Fatalf("read_file = %+v", r)
	}
	if r := run("read_file", map[string]any{"path": "../escape"}); !r.IsError {
		t.Fatalf("expected error on escape read, got %+v", r)
	}
	if r := run("glob", map[string]any{"pattern": "**/*.py"}); r.IsError || !strings.Contains(r.Content[0].Text, "a/hello.py") {
		t.Fatalf("glob = %+v", r)
	}
	if r := run("grep", map[string]any{"pattern": "norma"}); r.IsError || !strings.Contains(r.Content[0].Text, "a/hello.py:1:") {
		t.Fatalf("grep = %+v", r)
	}
	if r := run("write_todos", map[string]any{"todos": []string{"step 1", "step 2"}}); r.IsError || !strings.Contains(r.Content[0].Text, "- step 1") {
		t.Fatalf("write_todos = %+v", r)
	}
}
