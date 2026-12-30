package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Autumn-27/norma/contracts"
)

// Sentinel errors matching agent_runtime.sandbox.errors.
var (
	ErrSandboxPath               = errors.New("sandbox: invalid or escaping path")
	ErrSandboxDestroyed          = errors.New("sandbox: sandbox has been destroyed")
	ErrSandboxNotFound           = errors.New("sandbox: sandbox not found")
	ErrSandboxAlreadyProvisioned = errors.New("sandbox: sandbox already provisioned")
	ErrSandboxCleanup            = errors.New("sandbox: cleanup failed")
	ErrUnknownBackend            = errors.New("sandbox: unknown backend")
)

// ExecOptions configures a sandbox command execution.
type ExecOptions struct {
	Timeout time.Duration
	Env     map[string]string
	Cwd     string
}

// Backend is the modular SandboxBackend contract.
type Backend interface {
	Name() string
	Isolation() contracts.IsolationLevel
	Provision(ctx context.Context, spec contracts.SandboxSpec) (contracts.SandboxHandle, error)
	Exec(ctx context.Context, handle contracts.SandboxHandle, command []string, opts ExecOptions) (contracts.SandboxExecResult, error)
	ReadFile(ctx context.Context, handle contracts.SandboxHandle, path string) ([]byte, error)
	WriteFile(ctx context.Context, handle contracts.SandboxHandle, path string, content []byte) error
	ListFiles(ctx context.Context, handle contracts.SandboxHandle, path string) ([]string, error)
	Destroy(ctx context.Context, handle contracts.SandboxHandle) error
}

// EncodeSandboxID builds the canonical URL-escaped "<tenant>/<session>/<run>" sandbox ID.
func EncodeSandboxID(tenantID, sessionID, runID string) string {
	return url.PathEscape(tenantID) + "/" + url.PathEscape(sessionID) + "/" + url.PathEscape(runID)
}

// NormalizeBackendName resolves aliases ("local" -> "local_path", "docker" -> "docker_sandbox").
func NormalizeBackendName(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "local", "local_path":
		return "local_path"
	case "docker", "docker_sandbox":
		return "docker_sandbox"
	default:
		return strings.ToLower(strings.TrimSpace(name))
	}
}

// NewBackend constructs a SandboxBackend by name (or HARNESS_SANDBOX_BACKEND if empty).
func NewBackend(name, workspaceRoot string) (Backend, error) {
	if strings.TrimSpace(name) == "" {
		name = os.Getenv("HARNESS_SANDBOX_BACKEND")
	}
	norm := NormalizeBackendName(name)
	switch norm {
	case "local_path":
		return NewLocalPathBackend(workspaceRoot), nil
	case "docker_sandbox":
		return NewDockerBackend(workspaceRoot, DockerSettingsFromEnv()), nil
	default:
		return nil, fmt.Errorf("%w: %q (want local_path or docker_sandbox)", ErrUnknownBackend, name)
	}
}

// WorkspaceManager derives tenant/session/run working directories safely beneath
// a configured root and opens sandboxes through the configured SandboxBackend.
type WorkspaceManager struct {
	root    string
	sandbox Backend
}

// NewWorkspaceManager creates a WorkspaceManager rooted at workspaceRoot.
func NewWorkspaceManager(workspaceRoot string, backend Backend) (*WorkspaceManager, error) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return nil, fmt.Errorf("%w: workspace root must not be empty", ErrSandboxPath)
	}
	abs, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o750); err != nil {
		return nil, err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	if backend == nil {
		backend, err = NewBackend("", resolved)
		if err != nil {
			return nil, err
		}
	}
	return &WorkspaceManager{root: resolved, sandbox: backend}, nil
}

// Root returns the resolved workspace root path.
func (w *WorkspaceManager) Root() string { return w.root }

// Sandbox returns the active SandboxBackend.
func (w *WorkspaceManager) Sandbox() Backend { return w.sandbox }

// RootFor creates and returns <root>/<tenant>/<session>/<run> while rejecting
// invalid segments, symlink escapes, and case-insensitive directory aliases.
func (w *WorkspaceManager) RootFor(tenantID, sessionID, runID string) (string, error) {
	segs := []string{tenantID, sessionID, runID}
	for _, s := range segs {
		if err := ValidateSegment(s); err != nil {
			return "", err
		}
	}
	root, err := os.OpenRoot(w.root)
	if err != nil {
		return "", fmt.Errorf("%w: open root: %v", ErrSandboxPath, err)
	}
	defer func() { _ = root.Close() }()

	cur := ""
	for _, seg := range segs {
		parent := "."
		if cur != "" {
			parent = cur
		}
		// Reject case-equivalent alias collisions in the parent directory.
		if pf, err := root.Open(parent); err == nil {
			entries, rerr := pf.ReadDir(-1)
			_ = pf.Close()
			if rerr == nil {
				for _, e := range entries {
					if e.Name() != seg && strings.EqualFold(e.Name(), seg) {
						return "", fmt.Errorf("%w: case-equivalent alias %q collides with %q", ErrSandboxPath, seg, e.Name())
					}
				}
			}
		}

		next := seg
		if cur != "" {
			next = cur + "/" + seg
		}
		info, err := root.Lstat(next)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return "", fmt.Errorf("%w: segment %q is not a regular directory", ErrSandboxPath, next)
			}
		} else if errors.Is(err, os.ErrNotExist) {
			if err := root.Mkdir(next, 0o750); err != nil {
				return "", fmt.Errorf("%w: create dir %q: %v", ErrSandboxPath, next, err)
			}
		} else {
			return "", fmt.Errorf("%w: stat %q: %v", ErrSandboxPath, next, err)
		}
		cur = next
	}

	full := filepath.Join(w.root, tenantID, sessionID, runID)
	resolved, err := filepath.EvalSymlinks(full)
	if err != nil {
		return "", fmt.Errorf("%w: resolve path: %v", ErrSandboxPath, err)
	}
	rel, err := filepath.Rel(w.root, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: resolved path escapes root", ErrSandboxPath)
	}
	return resolved, nil
}

// OpenSandbox derives the confined directory and provisions a sandbox handle.
func (w *WorkspaceManager) OpenSandbox(ctx context.Context, tenantID, sessionID, runID, sandboxID string) (contracts.SandboxHandle, error) {
	dir, err := w.RootFor(tenantID, sessionID, runID)
	if err != nil {
		return contracts.SandboxHandle{}, err
	}
	if strings.TrimSpace(sandboxID) == "" {
		sandboxID = EncodeSandboxID(tenantID, sessionID, runID)
	}
	return w.sandbox.Provision(ctx, contracts.SandboxSpec{
		SandboxID:   sandboxID,
		TenantID:    tenantID,
		SessionID:   sessionID,
		RunID:       runID,
		HostWorkdir: dir,
	})
}
