# Security Policy

## Security Posture & Controls

Norma follows a fail-closed security model across both the core SDK and the HTTP/AG-UI harness service:

- **Authentication & Tenant Isolation:** Non-test environments fail closed (`HTTP 503`) unless `SF_HARNESS_SERVICE_TOKEN` is configured (verified with constant-time comparison). Test identity (`Bearer test-<tenant>`) is disabled by default and requires both `HARNESS_ENVIRONMENT=test` and `HARNESS_TEST_IDENTITY_ENABLED=true`. Runs, sessions, and AG-UI threads are strictly isolated by `(tenant_id, principal_id)`.
- **Workspace & Sandbox Confinement:** Per-run directories live at `<HARNESS_WORKSPACE_ROOT>/<tenant>/<session>/<run>` with segment validation, case-alias collision rejection, and `os.OpenRoot` (`openat`/`O_NOFOLLOW`) symlink-escape prevention. `HARNESS_SANDBOX_BACKEND=docker_sandbox` runs containers with `--network none`, `--cap-drop ALL`, `--security-opt no-new-privileges`, `--read-only`, `--tmpfs /tmp:rw,noexec,nosuid,size=64m`, and explicit memory/CPU/PID limits.
- **Tool Gating & HITL Approvals:** Tools listed in `HARNESS_APPROVAL_TOOLS` (or marked `approval_required_tools` in MCP configs) require explicit human approval over AG-UI interrupt/resume and fail closed on rejection, timeout, or headless REST runs.
- **Secret Redaction:** `observability.Redact` strips sensitive keys and secret patterns (Bearer/Basic headers, AWS `AKIA`/`ASIA` keys, inline credential pairs) before logging or CLI `--raw` wire dumps. API keys are resolved dynamically from environment variable names (`HARNESS_API_KEY_ENV`, `${VAR}` in MCP configs) and never persisted in telemetry.
- **Supply Chain Hygiene:** Runtime `npm install -g @vscode/ripgrep` auto-install is disabled by default (opt-in via `NORMA_RIPGREP_AUTO_INSTALL=1`). Automated CI runs `gosec`, `govulncheck`, and `golangci-lint` on every PR and weekly schedule.

## Running Security Checks Locally

```bash
make sec      # gosec high/medium scan on harness packages
make sec-all  # gosec full repo scan
make vuln     # govulncheck dependency & stdlib vulnerability scan
make lint     # golangci-lint (includes gosec, govet, staticcheck)
```

## Reporting a Vulnerability

Please report security issues privately via GitHub Security Advisories on `rogerdpm/Norma` rather than opening a public issue.
