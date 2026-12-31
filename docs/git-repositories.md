# Git Repositories in Norma (`forwardedProps.sf_runtime.git`, Contract v1)

Norma (`norma serve`) implements the Software Factory Git Repositories harness contract v1 (`forwardedProps.sf_runtime.git`). When a run includes workspace repositories, Norma clones them through `sf-proxy` into the run's working directory before the first model call and exposes dedicated `git_*` tools.

## Compatibility

- If `sf_runtime` or `sf_runtime.git` is absent or `null`, or `sf_runtime.git.repositories` is an empty array (`[]`), Norma performs no git operations, registers no `git_*` tools, and leaves prompts and cleanup unchanged.
- Unknown fields at every level of `sf_runtime.git` are ignored.
- Invalid `sf_runtime.git` payloads (unsupported/missing `version`, non-object `git`, missing or null `repositories`, invalid `checkout_dir`/`full_name`/`clone_url`/branch, duplicate dirs/IDs, >20 repositories) fail with HTTP `400 VALIDATION_ERROR` before contacting the model.

## Configuration Environment Variables

| Env Var | Default | Semantics |
| --- | --- | --- |
| `HARNESS_GIT_CLONE_DEPTH` | `50` | Shallow clone depth (`0` = full history of single branch) |
| `HARNESS_GIT_CLONE_CONCURRENCY` | `3` | Maximum concurrent clones per run |
| `HARNESS_GIT_CLONE_TIMEOUT_SECONDS` | `60` | Timeout per clone, fetch, commit, or push |
| `HARNESS_GIT_CHECKOUT_TIMEOUT_SECONDS` | `90` | Overall initial checkout timeout (bounded by run timeout) |
| `HARNESS_GIT_MAX_REPO_MB` | `500` | Maximum disk size per repository (MiB, symlinks not followed) |
| `HARNESS_GIT_MAX_TOTAL_MB` | `1024` | Maximum combined disk size across all repositories (MiB) |
| `HARNESS_GIT_CREDENTIAL_HELPER` | `<norma> git-credential-helper` | Optional override for credential helper command |

## Agent Tools

When repositories are checked out, Norma registers:

- **Always (read + write repos):** `git_status`, `git_diff` (32 KiB cap), `git_log` (default 10, max 50), `git_fetch` (origin only, `deepen` up to 200).
- **When at least one repository is `write`:** `git_branch`, `git_commit`, `git_push`.

Rules enforced by the tools:
- `repository` accepts either `checkout_dir` or `full_name`.
- Read-only repositories reject `git_branch`, `git_commit`, and `git_push` with `Push rejected: repository <full_name> is read-only in this workspace. A workspace admin can change it to write access.`, set `remote.origin.pushurl = disabled://read-only`, install a harness-owned `pre-push` hook, and block file writes in read-only checkout directories.
- Writes to `.git` internals are blocked on confined file tools (`sandbox.FileWritePolicy.BlockDotGit`).
- `.github/workflows/` changes are rejected on commit and push unless `allow_workflows: true` on a write repository.
- Pushes always target `HEAD:refs/heads/<branch>` on the payload's `clone_url` — no force push, tags, mirror push, or branch deletion.

## Security Model & Native Tools / Sandbox Caveat

- **No GitHub credentials in Norma:** Only `sf_runtime.session_token` is held in run memory and passed to network git commands as HTTP Basic (`x-access-token:<session_token>`) via a Linux anonymous `memfd_create` file descriptor (passed on FD 3 via `exec.Cmd.ExtraFiles`) and the hidden `norma git-credential-helper` subcommand, which verifies `protocol`, `host`, and `path` before answering via `pread`.
- **Trusted git overrides:** Every git subprocess runs without a shell, with a minimal allowlisted environment and `-c core.hooksPath=/dev/null -c core.fsmonitor=false -c protocol.file.allow=never -c protocol.ext.allow=never -c http.followRedirects=false -c submodule.recurse=false -c commit.gpgsign=false -c tag.gpgsign=false`.
- **Process hardening:** `norma serve` sets `prctl(PR_SET_DUMPABLE, 0)` on Linux at startup.
- **Redaction & cleanup:** `observability.RedactOutput` and `observability.StreamRedactor` scrub the session token, its Basic-auth base64 encoding, `Authorization` headers, and GitHub token prefixes (`ghs_`, `ghp_`, `ghu_`, `ghr_`, `github_pat_`) across tool outputs, streaming deltas, and AG-UI events (stderr capped at 2 KiB). Private temp dirs (hooks/HOME) and the run directory are deleted before emitting the terminal event.
- **Native tools & sandbox note:** `HARNESS_SANDBOX_BACKEND=local_path` confines Norma's workspace file tools within the harness process user. Note that enabling `HARNESS_ENABLE_NATIVE_TOOLS=true` attaches Norma's in-process `tool.DefaultTools` (including a host bash tool) which currently execute directly inside the harness process rather than inside `docker_sandbox`—exposing the harness OS user and bypassing `sandbox.FileWritePolicy`. Keep `HARNESS_ENABLE_NATIVE_TOOLS=false` (the default) for Git-enabled runs until native tool execution is routed through `docker_sandbox`.
