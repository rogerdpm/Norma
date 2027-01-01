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
- Read-only repositories reject `git_branch`, `git_commit`, and `git_push` with `Push rejected: repository <full_name> is read-only in this workspace. A workspace admin can change it to write access.`, set `remote.origin.pushurl = disabled://read-only`, and block file writes in read-only checkout directories.
- Writes to `.git` internals are blocked on confined file tools (`sandbox.FileWritePolicy.BlockDotGit`).
- `.github/workflows/` changes are rejected on commit and push unless `allow_workflows: true` on a write repository.
- Pushes always target `HEAD:refs/heads/<branch>` on the payload's `clone_url` — no force push, tags, mirror push, or branch deletion.

## Where read-only enforcement lives

Harness `git` subprocesses always pass `-c core.hooksPath=/dev/null`, so a repository `pre-push` hook never runs for `git_*` tools. Enforcement is layered as follows:

1. **`git_*` tool access checks** reject `git_branch`, `git_commit`, and `git_push` on read-only repositories.
2. **`sandbox.FileWritePolicy`** blocks confined `write_file` / `edit_file` writes into read-only checkout directories and any `.git` path.
3. **Native tools** (`HARNESS_ENABLE_NATIVE_TOOLS=true`): `Write` / `Edit` / `MultiEdit` resolve every symlink, including dangling links and missing parents, and then apply the same `FileWritePolicy`. Native `Bash` is started through a filesystem guard that relocates each checkout's `.git` directory into the private run dir, remounts read-only checkouts, relocated git dirs, and checkout gitfiles read-only when Linux user namespaces are available, denies remaining writes with Landlock, skips symlink write-allow rules, and puts a `git` wrapper first on `PATH` that resolves `-C`, `--git-dir`, and `--work-tree` against Git's effective directory before refusing mutating commands in read-only checkouts. Git metadata stays writable for harness `git_*` tools, which run outside the Bash guard.
4. **`remote.origin.pushurl = disabled://read-only`** blocks a plain `git push` from a read-only checkout.
5. **The proxy** still blocks read-only pushes server-side.

On Linux, if user namespaces are unavailable the guard falls back to Landlock allow-lists: Bash can write write-checkouts and the run temp directory, and read-only checkouts plus relocated git dirs stay unwritable. Checkout gitfiles are mode `0400`; a same-user process can still chmod them when the gitfile is not remounted read-only. Workspace-root files should then be edited with the native Write/Edit tools. Landlock ABI 1/2 is accepted only when read-only mounts succeeded, because those ABIs cannot restrict `truncate(2)`. If Landlock is unavailable, the ABI is too old to restrict truncate and read-only mounts failed, or the host is not Linux, native Bash is refused rather than run unguarded. Native file tools still apply `FileWritePolicy` after resolving symlinks. The proxy remains the server-side backstop for pushes. Native Bash cannot replace harness `git_*` tools for commit or push when git dirs are remounted read-only. `HARNESS_ENABLE_NATIVE_TOOLS` stays off unless explicitly enabled.

Clone failures emit `RUN_ERROR` with `code: "git_checkout_failed"`. The user-facing message is mapped to a short reason (`auth failed`, `repository not found`, `ref not found`, `network or proxy error`, or `timeout`). Raw git output is redacted and written to logs only.

## Security Model & Native Tools / Sandbox Caveat

- **No GitHub credentials in Norma:** Only `sf_runtime.session_token` is held in run memory and passed to network git commands as HTTP Basic (`x-access-token:<session_token>`) via a Linux anonymous `memfd_create` file descriptor (passed on FD 3 via `exec.Cmd.ExtraFiles`) and the hidden `norma git-credential-helper` subcommand, which verifies `protocol`, `host`, and `path` before answering via `pread`.
- **Trusted git overrides:** Every git subprocess runs without a shell, with a minimal allowlisted environment and `-c core.hooksPath=/dev/null -c core.fsmonitor=false -c protocol.file.allow=never -c protocol.ext.allow=never -c http.followRedirects=false -c submodule.recurse=false -c commit.gpgsign=false -c tag.gpgsign=false`.
- **Process hardening:** `norma serve` sets `prctl(PR_SET_DUMPABLE, 0)` on Linux at startup.
- **Redaction & cleanup:** `observability.RedactOutput` and `observability.StreamRedactor` scrub the session token, its Basic-auth base64 encoding, `Authorization` headers, and GitHub token prefixes (`ghs_`, `ghp_`, `ghu_`, `ghr_`, `github_pat_`) across tool outputs, streaming deltas, and AG-UI events (stderr capped at 2 KiB). Private temp dirs (hooks/HOME) and the run directory are deleted before emitting the terminal event.
- **Native tools:** `HARNESS_SANDBOX_BACKEND=local_path` confines Norma's workspace file tools within the harness process user. When `HARNESS_ENABLE_NATIVE_TOOLS=true` and the run has git repositories, native file tools honor `FileWritePolicy` and native Bash runs under the filesystem guard described above, or is refused when that guard cannot enforce. When `sf_runtime.git` is absent, native tools keep their previous unguarded behaviour. The default remains native tools disabled.
