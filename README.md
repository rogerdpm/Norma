# Norma

A general-purpose **Agent Harness SDK in Go**. Norma is the engine that turns a language model into an autonomous agent: a streaming tool-use loop that lets a model read, run, and reason its way through a task while you keep control of the prompt, the tools, and the safety boundary.

You point it at any model (via the **Anthropic** *or* **OpenAI** wire format), drive it with a **host-controlled system prompt**, and extend it with your own tools, permission policy, hooks, and subagents. It ships as a focused, near-dependency-free library — the loop, scheduler, and safety boundary are provider- and scenario-agnostic: they don't know whether they're driving a coding agent, a security auditor, or a customer-support bot.

**What you get out of the box:** dual-format streaming, a fail-closed tool system with the standard file/shell toolset, a four-stage permission pipeline, automatic context-window management, lifecycle hooks, subagents, MCP, plan mode, long-term memory, a skill system, background tasks, and multi-agent coordination — all behind one stateful `Session`.

Module path: `github.com/Autumn-27/norma` · Go 1.23+ (uses `iter`).

## Packages

| Package | Responsibility |
|---|---|
| `llm` | Vendor-neutral message model (`Message`/`ContentBlock`/`StreamEvent`) + `Provider` interface. `NewProvider(Config{Format})` builds an **Anthropic** or **OpenAI** adapter; both stream and support tool calls, normalized to one event type. |
| `tool` | `CoreTool` contract, fail-closed `Build` factory, `Registry`, a lightweight JSON-Schema validator, and the core tools: **Read, Write, Edit, MultiEdit, LS, Glob, Grep, Bash** (default set) plus opt-in **WebFetch** / **WebSearch** (network, permission-gated), **TodoWrite** (stateful planning), **AskUserQuestion** (structured mid-task questions), background-task tools (**TaskOutput/TaskStop/TaskList/Monitor**), and **deferred tools** — schemas withheld from the model to save context, discovered on demand via `SearchExtraTools` and invoked through `ExecuteExtraTool`. |
| `permission` | The safety boundary: `allow`/`deny`/`ask` decisions, six `PermissionMode`s, allow/deny rules with deny-priority, and the four-stage `Evaluate` pipeline. |
| `harness` | The loop: `Query` streams `Event`s (`iter.Seq2`), schedules tools (parallel for read-only, serial for mutating), pairs every `tool_use` with a `tool_result` (synthetic on deny/abort), enforces termination reasons, and threads cancellation. `QueryDeps` injects side effects for testing. |
| `compaction` | Context-window management: Snip / MicroCompact / Context Collapse / AutoCompact, a circuit breaker, reactive recovery from prompt-too-long, and non-destructive `compact_boundary` summaries. Invoked skills are re-injected verbatim after each boundary so their instructions survive summarization. |
| `hook` | Eight lifecycle hooks (PreToolUse, PostToolUse, Stop, …) as Go callbacks that can block, rewrite input, inject context, or gate the Stop transition. |
| `subagent` | An `Agent` tool that delegates to isolated child agents reusing the same loop, with a recursion-depth guard. |
| `mcp` | Model Context Protocol integration: a stdio JSON-RPC client and in-process servers, exposing tools as `mcp__<server>__<tool>`. |
| `plan` | Plan mode: read-only exploration → `ExitPlanMode` presents a plan for approval → the permission mode flips mid-loop so the agent can implement. |
| `memory` | Persistent long-term memory: markdown-with-frontmatter files + a `MEMORY.md` index, relevance selection, staleness warnings, and `RecallMemory`/`RecordMemory` tools. |
| `skill` | Named, reusable instruction packages loaded from `SKILL.md` files (YAML frontmatter — `name`/`description`/`license`/`compatibility`/`mcps` — plus a Markdown body). A `Skill` tool injects a chosen skill's procedure on demand as standing guidance that survives compaction, and can unlock a skill's declared MCP tools on invocation. |
| `coordinator` | Coordinator mode: a top-level agent that decomposes work and delegates to isolated `worker` subagents — LLM-driven (Agent tool + system segment) or programmatic (`RunParallel` fan-out). |
| `agentcore` | The public entry point: a stateful `Session` whose `Prompt`/`PromptMessages` streams the loop, plus a one-shot `Run`. Aggregates everything above, and optionally persists an append-only JSONL transcript so a session can be resumed (`Session.Resume`). |
| `contracts` | Provider-neutral harness contracts (`RunRequest`, `RunResponse`, `RunStatus`, `ErrorEnvelope`, `HarnessEvent`, `SFRuntimeConfig`, `SandboxSpec`/`Handle`, `AgentHarness`). |
| `observability` | Recursive secret redaction (`Redact`), strict 8-field `NormalizedTraceFields` allowlist, bounded-cardinality `Metrics`, and safe operation/LLM span helpers. |
| `sandbox` | `WorkspaceManager` (`<root>/<tenant>/<session>/<run>` with `os.OpenRoot` symlink confinement), modular `SandboxBackend` (`local_path` + hardened `docker_sandbox`), and 7 workspace-confined file tools. |
| `gitops` | Per-run Git repository checkout, FD-3 `memfd` credential helper (`norma git-credential-helper`), read-only/workflow guards, and 7 Norma git tools (`git_status`, `git_diff`, `git_log`, `git_fetch`, `git_branch`, `git_commit`, `git_push`). |
| `a2ui` | A2UI v1.0 over AG-UI validator, 9-component basic catalog allowlist, `SurfaceCollector` (duplicate `createSurface` & limit hardening), `ask_user_question`/`render_a2ui` Norma tools, and `a2uiAction` intake. |
| `agui` | AG-UI v1.0 over SSE transport (`POST /invocations`, `POST /api/ag-ui`, `GET /ping` `Healthy`/`HealthyBusy`), stateful/stateless `Hub`, and async HITL approval interrupt/resume with TTL expiry and LRU eviction. |
| `runtime` | `HARNESS_*`/`SF_*` configuration, `IdentityProvider` (service-token + fail-closed 503 + test-identity), `OwnershipStore`, async `RunManager`, Software Factory `TopologyHeartbeat`, and `NormaHarness`. |
| `server` | HTTP composition root exposing `/health/live`, `/health/ready`, `/ping`, `/v1/runs*`, `/v1/sessions*`, `/invocations`, and `/api/ag-ui`. |

## Harness HTTP Server & CLI (`cmd/norma`)

`norma` provides feature parity with `rogerdpm/agent_harnesses` over both REST and AG-UI v1.0 SSE (default port `8004`):

```bash
# Local dev server (test identity enabled, port 8004)
HARNESS_MODEL=gpt-4o HARNESS_PROVIDER=openai HARNESS_API_KEY_ENV=OPENAI_API_KEY make run-dev

# Probe health & AgentCore ping
export AGENT_HARNESS_CLI_TOKEN=test-tenant-a
go run ./cmd/norma ping --transport agui

# Run over AG-UI SSE with interactive/scripted approval handling
go run ./cmd/norma run --transport agui --session-id demo --message "Create hello.py"
go run ./cmd/norma resume --thread-id demo --interrupt-id <ID>

# Run over REST
go run ./cmd/norma run --wait --message "Summarize the workspace"
```

See [docs/gap-analysis.md](docs/gap-analysis.md) for the full feature-parity matrix, [docs/git-repositories.md](docs/git-repositories.md) for per-run Git repository support, and [SECURITY.md](SECURITY.md) for security controls.

## Quick start

```go
prov, _ := llm.NewProvider(llm.Config{Format: llm.FormatAnthropic, Model: "your-model-name"})
// or:  llm.Config{Format: llm.FormatOpenAI, BaseURL: "https://api.deepseek.com/v1", Model: "deepseek-chat"}

sess := agentcore.NewSession(agentcore.Options{
    Provider:       prov,
    SystemPrompt:   []string{"You are a helpful coding agent."}, // the SDK injects NO preset prompt
    PermissionMode: permission.ModeDefault,
    CanUseTool:     myApprovalCallback, // gates mutating tools
})

for ev, err := range sess.Prompt(ctx, "Add a /health endpoint and run the tests.") {
    if err != nil { /* ... */ }
    if ev.Kind == harness.KindText { fmt.Print(ev.Text) }
}
```

## CLI demo

```bash
go build -o agentcore ./cmd/agentcore

ANTHROPIC_API_KEY=... ./agentcore -provider anthropic -model your-model-name
OPENAI_API_KEY=...    ./agentcore -provider openai    -model gpt-4o
./agentcore -provider openai -model gpt-4o -yes -p "summarize the go files here"
```

Mutating tools (Write/Edit/Bash) prompt for approval unless `-yes` is set. Supply your own system prompt with `-system FILE`.

## Design highlights

- **Dual wire formats, one model.** Both adapters translate to/from a single Anthropic-style content-block model, so the loop and tools never change when you switch providers. Reasoning models' `reasoning_content` surfaces as thinking events.
- **Host owns the prompt.** The SDK ships no preset system prompt — `Options.SystemPrompt` is yours. Coding / security-audit prompts live in `examples/`, not the core.
- **Fail-closed tools.** New tools default to not-read-only, not-concurrency-safe, approval-required. Read-only tools opt in and become eligible for parallel execution.
- **`iter.Seq2` streaming.** `Prompt` and `Query` are range-over-func iterators; cancellation is via `context.Context`.

## Examples

- `examples/custom-llm` — three provider configs + a custom non-coding prompt + a custom tool.
- `examples/coding-agent` — full coding agent with interactive permissions, a PreToolUse hook, and compaction.
- `examples/security-audit` — read-only auditor that delegates to a subagent.
- `examples/planner-memory` — plan mode (explore → approve → implement) plus persistent memory.

## Tests, Security & Release

```bash
make test             # full test suite
make test-contracts   # race-enabled HTTP/AG-UI/A2UI/sandbox/MCP contract tests
make sec              # gosec security scan
make vuln             # govulncheck vulnerability scan
make release-check    # validate .goreleaser.yaml
make release-snapshot # build local multi-platform snapshot release
```

## Scope

Implements the core loop, dual providers, tools, the full permission pipeline, compaction, hooks, subagents, MCP (stdio + Streamable HTTP + config manager), plan mode, long-term memory, the skill system, background tasks, deferred tools, transcript persistence with resume, coordinator multi-agent orchestration, plus the HTTP/REST/AG-UI v1.0/A2UI v1.0 harness service, Software Factory runtime & topology heartbeats, modular sandboxes (`local_path` + `docker_sandbox`), and GoReleaser/gosec/govulncheck automation.
