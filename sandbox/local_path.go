package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/norma/contracts"
)

const defaultLocalExecTimeout = 60 * time.Second

// LocalPathBackend implements SandboxBackend with path-confined host directories.
type LocalPathBackend struct {
	rootDir   string
	mu        sync.RWMutex
	sessions  map[string]contracts.SandboxHandle
	destroyed map[string]bool
}

// NewLocalPathBackend creates a LocalPathBackend anchored at rootDir.
func NewLocalPathBackend(rootDir string) *LocalPathBackend {
	return &LocalPathBackend{
		rootDir:   rootDir,
		sessions:  make(map[string]contracts.SandboxHandle),
		destroyed: make(map[string]bool),
	}
}

func (b *LocalPathBackend) Name() string                        { return "local_path" }
func (b *LocalPathBackend) Isolation() contracts.IsolationLevel { return contracts.IsolationPath }

func (b *LocalPathBackend) Provision(_ context.Context, spec contracts.SandboxSpec) (contracts.SandboxHandle, error) {
	if strings.TrimSpace(spec.SandboxID) == "" {
		return contracts.SandboxHandle{}, fmt.Errorf("%w: sandbox_id required", ErrSandboxPath)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.destroyed[spec.SandboxID] {
		return contracts.SandboxHandle{}, ErrSandboxDestroyed
	}
	if _, exists := b.sessions[spec.SandboxID]; exists {
		return contracts.SandboxHandle{}, ErrSandboxAlreadyProvisioned
	}
	dir := spec.HostWorkdir
	if dir == "" {
		wm, err := NewWorkspaceManager(b.rootDir, b)
		if err != nil {
			return contracts.SandboxHandle{}, err
		}
		dir, err = wm.RootFor(spec.TenantID, spec.SessionID, spec.RunID)
		if err != nil {
			return contracts.SandboxHandle{}, err
		}
	} else {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return contracts.SandboxHandle{}, err
		}
		if b.rootDir != "" {
			absRoot, err := filepath.EvalSymlinks(b.rootDir)
			if err == nil {
				absDir, derr := filepath.EvalSymlinks(dir)
				if derr != nil {
					return contracts.SandboxHandle{}, derr
				}
				rel, rerr := filepath.Rel(absRoot, absDir)
				if rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					return contracts.SandboxHandle{}, fmt.Errorf("%w: host_workdir escapes root", ErrSandboxPath)
				}
				dir = absDir
			}
		}
	}
	h := contracts.SandboxHandle{
		SandboxID:  spec.SandboxID,
		Backend:    b.Name(),
		WorkingDir: dir,
		Isolation:  b.Isolation(),
	}
	b.sessions[spec.SandboxID] = h
	return h, nil
}

func (b *LocalPathBackend) lookup(id string) (contracts.SandboxHandle, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.destroyed[id] {
		return contracts.SandboxHandle{}, ErrSandboxDestroyed
	}
	h, ok := b.sessions[id]
	if !ok {
		return contracts.SandboxHandle{}, ErrSandboxNotFound
	}
	return h, nil
}

func (b *LocalPathBackend) Exec(ctx context.Context, handle contracts.SandboxHandle, command []string, opts ExecOptions) (contracts.SandboxExecResult, error) {
	h, err := b.lookup(handle.SandboxID)
	if err != nil {
		return contracts.SandboxExecResult{}, err
	}
	if len(command) == 0 || strings.TrimSpace(command[0]) == "" {
		return contracts.SandboxExecResult{}, errors.New("sandbox: command must not be empty")
	}
	timeout := opts.Timeout
	if timeout < 0 {
		return contracts.SandboxExecResult{}, errors.New("sandbox: timeout must be positive")
	}
	if timeout == 0 {
		timeout = defaultLocalExecTimeout
	}
	workdir := h.WorkingDir
	if strings.TrimSpace(opts.Cwd) != "" {
		clean, cerr := CleanRelativePath(opts.Cwd, true)
		if cerr != nil {
			return contracts.SandboxExecResult{}, cerr
		}
		if clean != "." {
			workdir = filepath.Join(h.WorkingDir, clean)
		}
	}

	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// #nosec G204 -- SandboxBackend.Exec executes caller-specified argv directly without a shell.
	cmd := exec.CommandContext(cctx, command[0], command[1:]...)
	cmd.Dir = workdir
	setProcessGroup(cmd)
	env := os.Environ()
	for k, v := range opts.Env {
		env = append(env, k+"="+v)
	}
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return contracts.SandboxExecResult{ExitCode: 127, Stderr: err.Error()}, nil
		}
		return contracts.SandboxExecResult{}, err
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		if err == nil {
			return contracts.SandboxExecResult{ExitCode: 0, Stdout: stdout.String(), Stderr: stderr.String()}, nil
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return contracts.SandboxExecResult{ExitCode: ee.ExitCode(), Stdout: stdout.String(), Stderr: stderr.String()}, nil
		}
		return contracts.SandboxExecResult{}, err
	case <-cctx.Done():
		killProcessGroup(cmd)
		<-done //nolint:errcheck // wait for the killed process; its exit error is expected
		if errors.Is(cctx.Err(), context.DeadlineExceeded) {
			return contracts.SandboxExecResult{ExitCode: -1, Stdout: stdout.String(), Stderr: "command timed out", TimedOut: true}, nil
		}
		return contracts.SandboxExecResult{}, ctx.Err()
	}
}

func (b *LocalPathBackend) ReadFile(_ context.Context, handle contracts.SandboxHandle, path string) ([]byte, error) {
	h, err := b.lookup(handle.SandboxID)
	if err != nil {
		return nil, err
	}
	return ReadConfinedFile(h.WorkingDir, path, 0)
}

func (b *LocalPathBackend) WriteFile(_ context.Context, handle contracts.SandboxHandle, path string, content []byte) error {
	h, err := b.lookup(handle.SandboxID)
	if err != nil {
		return err
	}
	return WriteConfinedFile(h.WorkingDir, path, content)
}

func (b *LocalPathBackend) ListFiles(_ context.Context, handle contracts.SandboxHandle, path string) ([]string, error) {
	h, err := b.lookup(handle.SandboxID)
	if err != nil {
		return nil, err
	}
	return ListConfinedFiles(h.WorkingDir, path)
}

func (b *LocalPathBackend) Destroy(_ context.Context, handle contracts.SandboxHandle) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.sessions, handle.SandboxID)
	b.destroyed[handle.SandboxID] = true
	return nil
}
