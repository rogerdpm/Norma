package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/norma/contracts"
)

const containerWorkdir = "/workspace"

// DockerSettings configures DockerSandboxBackend (matching HARNESS_SANDBOX_DOCKER_*).
type DockerSettings struct {
	Image     string
	Network   string
	Memory    string
	CPUs      string
	PidsLimit string
	User      string
	DockerBin string
	Timeout   time.Duration
}

// DockerSettingsFromEnv reads HARNESS_SANDBOX_DOCKER_* variables with secure defaults.
func DockerSettingsFromEnv() DockerSettings {
	defaultUser := "65534:65534"
	if uid := os.Getuid(); uid != 0 {
		defaultUser = fmt.Sprintf("%d:%d", uid, os.Getgid())
	}
	timeout := 60 * time.Second
	if raw := strings.TrimSpace(os.Getenv("HARNESS_SANDBOX_DOCKER_TIMEOUT_SECONDS")); raw != "" {
		if secs, err := strconv.ParseFloat(raw, 64); err == nil && secs > 0 {
			timeout = time.Duration(secs * float64(time.Second))
		}
	}
	return DockerSettings{
		Image:     envDefault("HARNESS_SANDBOX_DOCKER_IMAGE", "alpine:3.21"),
		Network:   envDefault("HARNESS_SANDBOX_DOCKER_NETWORK", "none"),
		Memory:    envDefault("HARNESS_SANDBOX_DOCKER_MEMORY", "512m"),
		CPUs:      envDefault("HARNESS_SANDBOX_DOCKER_CPUS", "1"),
		PidsLimit: envDefault("HARNESS_SANDBOX_DOCKER_PIDS_LIMIT", "256"),
		User:      envDefault("HARNESS_SANDBOX_DOCKER_USER", defaultUser),
		DockerBin: envDefault("HARNESS_SANDBOX_DOCKER_BIN", "docker"),
		Timeout:   timeout,
	}
}

func envDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// DockerRunner executes docker CLI invocations (injectable for offline testing).
type DockerRunner func(ctx context.Context, bin string, args ...string) (stdout, stderr string, exitCode int, err error)

func defaultDockerRunner(ctx context.Context, bin string, args ...string) (string, string, int, error) {
	// #nosec G204 -- DockerBackend invokes configured docker CLI binary with explicit argv (no shell).
	cmd := exec.CommandContext(ctx, bin, args...)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err == nil {
		return out.String(), errBuf.String(), 0, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out.String(), errBuf.String(), ee.ExitCode(), nil
	}
	return out.String(), errBuf.String(), -1, err
}

// DockerBackend implements SandboxBackend with hardened per-run Docker containers.
type DockerBackend struct {
	rootDir   string
	settings  DockerSettings
	run       DockerRunner
	mu        sync.RWMutex
	sessions  map[string]contracts.SandboxHandle
	destroyed map[string]bool
}

// NewDockerBackend creates a DockerBackend with hardened container defaults.
func NewDockerBackend(rootDir string, settings DockerSettings) *DockerBackend {
	return &DockerBackend{
		rootDir:   rootDir,
		settings:  settings,
		run:       defaultDockerRunner,
		sessions:  make(map[string]contracts.SandboxHandle),
		destroyed: make(map[string]bool),
	}
}

// WithRunner replaces the docker CLI runner (for tests).
func (d *DockerBackend) WithRunner(r DockerRunner) *DockerBackend {
	d.run = r
	return d
}

func (d *DockerBackend) Name() string                        { return "docker_sandbox" }
func (d *DockerBackend) Isolation() contracts.IsolationLevel { return contracts.IsolationContainer }

// CreateArgs builds the hardened `docker create` argument vector.
func (d *DockerBackend) CreateArgs(hostWorkdir string) []string {
	return []string{
		"create",
		"--network", d.settings.Network,
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--read-only",
		"--tmpfs", "/tmp:rw,noexec,nosuid,size=64m",
		"--memory", d.settings.Memory,
		"--cpus", d.settings.CPUs,
		"--pids-limit", d.settings.PidsLimit,
		"--user", d.settings.User,
		"--workdir", containerWorkdir,
		"--mount", "type=bind,source=" + hostWorkdir + ",target=" + containerWorkdir,
		d.settings.Image,
		"sleep", "infinity",
	}
}

func (d *DockerBackend) Provision(ctx context.Context, spec contracts.SandboxSpec) (contracts.SandboxHandle, error) {
	if strings.TrimSpace(spec.SandboxID) == "" {
		return contracts.SandboxHandle{}, fmt.Errorf("%w: sandbox_id required", ErrSandboxPath)
	}
	d.mu.Lock()
	if d.destroyed[spec.SandboxID] {
		d.mu.Unlock()
		return contracts.SandboxHandle{}, ErrSandboxDestroyed
	}
	if _, exists := d.sessions[spec.SandboxID]; exists {
		d.mu.Unlock()
		return contracts.SandboxHandle{}, ErrSandboxAlreadyProvisioned
	}
	d.mu.Unlock()

	dir := spec.HostWorkdir
	if dir == "" {
		wm, err := NewWorkspaceManager(d.rootDir, d)
		if err != nil {
			return contracts.SandboxHandle{}, err
		}
		dir, err = wm.RootFor(spec.TenantID, spec.SessionID, spec.RunID)
		if err != nil {
			return contracts.SandboxHandle{}, err
		}
	} else if err := os.MkdirAll(dir, 0o750); err != nil {
		return contracts.SandboxHandle{}, err
	}

	stdout, stderr, code, err := d.run(ctx, d.settings.DockerBin, d.CreateArgs(dir)...)
	if err != nil || code != 0 {
		return contracts.SandboxHandle{}, fmt.Errorf("sandbox: docker create failed (exit %d): %s %v", code, strings.TrimSpace(stderr), err)
	}
	cid := strings.TrimSpace(stdout)
	if cid == "" {
		return contracts.SandboxHandle{}, errors.New("sandbox: docker create returned empty container id")
	}
	_, stderr, code, err = d.run(ctx, d.settings.DockerBin, "start", cid)
	if err != nil || code != 0 {
		_, _, _, _ = d.run(context.Background(), d.settings.DockerBin, "rm", "-f", cid)
		return contracts.SandboxHandle{}, fmt.Errorf("sandbox: docker start failed (exit %d): %s %v", code, strings.TrimSpace(stderr), err)
	}

	h := contracts.SandboxHandle{
		SandboxID:   spec.SandboxID,
		Backend:     d.Name(),
		WorkingDir:  dir,
		Isolation:   d.Isolation(),
		ContainerID: cid,
		Metadata:    map[string]any{"container_workdir": containerWorkdir},
	}
	d.mu.Lock()
	d.sessions[spec.SandboxID] = h
	d.mu.Unlock()
	return h, nil
}

func (d *DockerBackend) lookup(id string) (contracts.SandboxHandle, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.destroyed[id] {
		return contracts.SandboxHandle{}, ErrSandboxDestroyed
	}
	h, ok := d.sessions[id]
	if !ok {
		return contracts.SandboxHandle{}, ErrSandboxNotFound
	}
	return h, nil
}

func (d *DockerBackend) Exec(ctx context.Context, handle contracts.SandboxHandle, command []string, opts ExecOptions) (contracts.SandboxExecResult, error) {
	h, err := d.lookup(handle.SandboxID)
	if err != nil {
		return contracts.SandboxExecResult{}, err
	}
	if len(command) == 0 || strings.TrimSpace(command[0]) == "" {
		return contracts.SandboxExecResult{}, errors.New("sandbox: command must not be empty")
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = d.settings.Timeout
	}
	cwd := containerWorkdir
	if strings.TrimSpace(opts.Cwd) != "" {
		clean, cerr := CleanRelativePath(opts.Cwd, true)
		if cerr != nil {
			return contracts.SandboxExecResult{}, cerr
		}
		if clean != "." {
			cwd = containerWorkdir + "/" + clean
		}
	}

	args := []string{"exec", "-w", cwd}
	for k, v := range opts.Env {
		args = append(args, "-e", k+"="+v)
	}
	args = append(args, h.ContainerID)
	args = append(args, command...)

	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stdout, stderr, code, err := d.run(cctx, d.settings.DockerBin, args...)
	if err != nil {
		if errors.Is(cctx.Err(), context.DeadlineExceeded) {
			_, _, _, _ = d.run(context.Background(), d.settings.DockerBin, "kill", h.ContainerID)
			_, _, _, _ = d.run(context.Background(), d.settings.DockerBin, "start", h.ContainerID)
			return contracts.SandboxExecResult{ExitCode: -1, Stdout: stdout, Stderr: "command timed out", TimedOut: true}, nil
		}
		return contracts.SandboxExecResult{}, err
	}
	return contracts.SandboxExecResult{ExitCode: code, Stdout: stdout, Stderr: stderr}, nil
}

func (d *DockerBackend) ReadFile(_ context.Context, handle contracts.SandboxHandle, path string) ([]byte, error) {
	h, err := d.lookup(handle.SandboxID)
	if err != nil {
		return nil, err
	}
	return ReadConfinedFile(h.WorkingDir, path, 0)
}

func (d *DockerBackend) WriteFile(_ context.Context, handle contracts.SandboxHandle, path string, content []byte) error {
	h, err := d.lookup(handle.SandboxID)
	if err != nil {
		return err
	}
	return WriteConfinedFile(h.WorkingDir, path, content)
}

func (d *DockerBackend) ListFiles(_ context.Context, handle contracts.SandboxHandle, path string) ([]string, error) {
	h, err := d.lookup(handle.SandboxID)
	if err != nil {
		return nil, err
	}
	return ListConfinedFiles(h.WorkingDir, path)
}

func (d *DockerBackend) Destroy(ctx context.Context, handle contracts.SandboxHandle) error {
	d.mu.Lock()
	h, exists := d.sessions[handle.SandboxID]
	delete(d.sessions, handle.SandboxID)
	d.destroyed[handle.SandboxID] = true
	d.mu.Unlock()

	cid := h.ContainerID
	if cid == "" {
		cid = handle.ContainerID
	}
	if !exists && cid == "" {
		return nil
	}
	_, stderr, code, err := d.run(ctx, d.settings.DockerBin, "rm", "-f", cid)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrSandboxCleanup, err)
	}
	if code != 0 {
		low := strings.ToLower(stderr)
		if strings.Contains(low, "no such container") || strings.Contains(low, "no such object") {
			return nil
		}
		return fmt.Errorf("%w: docker rm exited %d: %s", ErrSandboxCleanup, code, strings.TrimSpace(stderr))
	}
	return nil
}
