package runtime

import (
	"container/list"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/Autumn-27/norma/a2ui"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/contracts"
	"github.com/Autumn-27/norma/gitops"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/mcp"
	"github.com/Autumn-27/norma/observability"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/sandbox"
	"github.com/Autumn-27/norma/tool"
)

// History bounds matching agent_harnesses OpenAIAgentHarness.
const (
	MaxSessions     = 256
	MaxHistoryChars = 200_000
)

const defaultNormaSystemPrompt = "You are Norma, an autonomous coding and engineering agent operating inside a confined workspace. Use the available workspace tools to inspect and modify files cleanly, verify your changes, and report concisely."

// ProviderFactory builds an llm.Provider for a HarnessTask (injectable for tests).
type ProviderFactory func(cfg Config, task contracts.HarnessTask) (llm.Provider, error)

// NormaHarness adapts Norma's agentcore.Session to the provider-neutral
// contracts.AgentHarness interface, supporting Software Factory gateway routing,
// stateless history replay, HITL approval gating, A2UI v1.0, MCP tools, and
// workspace-confined file tools.
type NormaHarness struct {
	cfg             Config
	mcpManager      *mcp.Manager
	providerFactory ProviderFactory

	mu      sync.Mutex
	cancels map[string]context.CancelFunc
	histLRU *list.List
	histMap map[string]*list.Element
}

type sessionHistEntry struct {
	sessionID string
	messages  []llm.Message
}

// NewNormaHarness builds a NormaHarness from Config and an optional MCP Manager.
func NewNormaHarness(cfg Config, mcpMgr *mcp.Manager) *NormaHarness {
	return &NormaHarness{
		cfg:             cfg,
		mcpManager:      mcpMgr,
		providerFactory: DefaultProviderFactory,
		cancels:         make(map[string]context.CancelFunc),
		histLRU:         list.New(),
		histMap:         make(map[string]*list.Element),
	}
}

// WithProviderFactory overrides LLM provider construction (for deterministic tests).
func (h *NormaHarness) WithProviderFactory(fn ProviderFactory) *NormaHarness {
	h.providerFactory = fn
	return h
}

// DefaultProviderFactory builds a Norma llm.Provider from Config or task.SFRuntime.
func DefaultProviderFactory(cfg Config, task contracts.HarnessTask) (llm.Provider, error) {
	if task.SFRuntime != nil {
		return llm.NewProvider(llm.Config{
			Format:       llm.FormatOpenAI,
			BaseURL:      strings.TrimRight(task.SFRuntime.GatewayBaseURL, "/"),
			APIKey:       "sf-gateway-managed",
			Model:        task.SFRuntime.Model,
			ExtraHeaders: map[string]string{"X-Agent-Token": task.SFRuntime.SessionToken},
		})
	}
	model := cfg.Model
	if model == "" || model == "unconfigured" {
		return nil, errors.New("runtime: model is not configured")
	}
	var format llm.Format
	baseURL := cfg.BaseURL
	apiKey := cfg.ResolveAPIKey()
	switch strings.ToLower(strings.TrimSpace(cfg.Provider)) {
	case "anthropic":
		format = llm.FormatAnthropic
	case "openai-responses":
		format = llm.FormatOpenAIResponses
	case "openai":
		format = llm.FormatOpenAI
	case "openai_compatible":
		format = llm.FormatOpenAI
	case "ollama":
		format = llm.FormatOpenAI
		if baseURL == "" {
			baseURL = "http://localhost:11434/v1"
		}
		if apiKey == "" {
			apiKey = "ollama"
		}
	default:
		return nil, fmt.Errorf("runtime: unsupported provider %q", cfg.Provider)
	}
	return llm.NewProvider(llm.Config{
		Format:  format,
		BaseURL: baseURL,
		APIKey:  apiKey,
		Model:   model,
	})
}

// Start launches a Norma agentcore.Session for task and streams normalized HarnessEvents.
func (h *NormaHarness) Start(ctx context.Context, task contracts.HarnessTask, onApproval contracts.ApprovalFunc) (<-chan contracts.HarnessEvent, error) {
	prov, err := h.providerFactory(h.cfg, task)
	if err != nil {
		return nil, err
	}

	timeout := task.Timeout
	if timeout <= 0 {
		timeout = h.cfg.DefaultTimeout()
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	h.mu.Lock()
	h.cancels[task.RunID] = cancel
	h.mu.Unlock()

	evCh := make(chan contracts.HarnessEvent, 128)
	go func() {
		defer func() {
			cancel()
			h.mu.Lock()
			delete(h.cancels, task.RunID)
			h.mu.Unlock()
			close(evCh)
		}()
		h.execute(runCtx, prov, task, onApproval, evCh)
	}()
	return evCh, nil
}

// Cancel aborts a running task by runID.
func (h *NormaHarness) Cancel(runID string) error {
	h.mu.Lock()
	cancel := h.cancels[runID]
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

func (h *NormaHarness) execute(ctx context.Context, prov llm.Provider, task contracts.HarnessTask, onApproval contracts.ApprovalFunc, evCh chan<- contracts.HarnessEvent) {
	sessionToken := ""
	if task.SFRuntime != nil {
		sessionToken = task.SFRuntime.SessionToken
	}

	// Step 1: Check out workspace Git repositories before assembling tools or calling the model (§4.3 & §9).
	var gitMgr *gitops.RunManager
	if task.SFRuntime != nil && task.SFRuntime.Git.HasRepositories() {
		mgr, err := gitops.CheckoutAll(ctx, task.WorkingDir, task.SFRuntime.Git, sessionToken, h.cfg.GitOptions(), func(ev contracts.HarnessEvent) {
			evCh <- ev
		})
		if err != nil {
			cat := "git_checkout_failed"
			msg := observability.TruncateRedacted(err.Error(), 2048, sessionToken)
			if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
				cat = "cancelled"
				msg = "Run cancelled during git checkout."
			}
			evCh <- contracts.HarnessEvent{Kind: contracts.EventError, ErrorMsg: msg, Category: cat}
			return
		}
		gitMgr = mgr
		defer gitMgr.Cleanup()
	}

	// Step 2: Connect per-run Runtime MCP servers before assembling tools or calling the model (§4.2 & §9).
	var runtimeMCP *mcp.RuntimeManager
	if task.SFRuntime != nil && task.SFRuntime.MCP.HasServers() {
		mgr, err := mcp.ConnectRuntime(ctx, task.SFRuntime.MCP, sessionToken, h.cfg.MCPOptions(), func(ev contracts.HarnessEvent) {
			evCh <- ev
		})
		if err != nil {
			cat := "cancelled"
			msg := "Run cancelled during MCP connect."
			if !errors.Is(err, context.Canceled) && !errors.Is(ctx.Err(), context.Canceled) {
				cat = "provider"
				msg = observability.TruncateRedacted(err.Error(), 2048, sessionToken)
			}
			evCh <- contracts.HarnessEvent{Kind: contracts.EventError, ErrorMsg: msg, Category: cat}
			return
		}
		runtimeMCP = mgr
		defer runtimeMCP.Close()
	}

	// Assemble tools: workspace-confined file tools by default (or native Norma tools if opted in).
	var tools []tool.CoreTool
	if h.cfg.EnableNativeBashTools {
		if gitMgr != nil {
			if err := gitMgr.EnableNativeToolGuard(); err != nil {
				gitMgr.Cleanup()
				evCh <- contracts.HarnessEvent{Kind: contracts.EventError, ErrorMsg: observability.TruncateRedacted("git_checkout_failed: native tool guard: "+err.Error(), 2048, sessionToken), Category: "git_checkout_failed"}
				return
			}
			guard := gitMgr.NativeGuard()
			tools = append(tools, sandbox.NativeToolsForGitRun(task.WorkingDir, sandbox.FileWritePolicy{
				BlockDotGit:  true,
				ReadOnlyDirs: gitMgr.ReadOnlyDirs(),
			}, sandbox.FSGuard{ConfigPath: guard.ConfigPath, BinDir: guard.BinDir, TmpDir: guard.TmpDir})...)
		} else {
			tools = append(tools, tool.DefaultTools()...)
		}
	} else if task.WorkingDir != "" {
		if gitMgr != nil {
			tools = append(tools, sandbox.ConfinedToolsWithPolicy(task.WorkingDir, sandbox.FileWritePolicy{
				BlockDotGit:  true,
				ReadOnlyDirs: gitMgr.ReadOnlyDirs(),
			})...)
		} else {
			tools = append(tools, sandbox.ConfinedTools(task.WorkingDir)...)
		}
	}
	if gitMgr != nil {
		tools = append(tools, gitops.Tools(gitMgr)...)
	}
	// Never merge process-wide MCP servers (HARNESS_MCP_CONFIG_PATH) into Software Factory runs (§5 & §9).
	if task.SFRuntime == nil && h.mcpManager != nil {
		tools = append(tools, h.mcpManager.CoreTools()...)
	}
	if runtimeMCP != nil {
		tools = append(tools, runtimeMCP.CoreTools()...)
	}

	var collector *a2ui.SurfaceCollector
	a2uiEnabled := task.SFRuntime != nil && task.SFRuntime.A2UIV1Enabled()
	if a2uiEnabled {
		var negotiated []string
		if task.SFRuntime.A2UI != nil {
			negotiated = task.SFRuntime.A2UI.Components
		}
		collector = a2ui.NewSurfaceCollector(task.RunID, negotiated)
		tools = append(tools, a2ui.Tools(collector)...)
	}

	// Build system prompt segments.
	var systemSegs []string
	switch {
	case task.SFRuntime != nil && strings.TrimSpace(task.SFRuntime.Instructions) != "":
		systemSegs = append(systemSegs, task.SFRuntime.Instructions)
	case strings.TrimSpace(task.SystemPrompt) != "":
		systemSegs = append(systemSegs, task.SystemPrompt)
	default:
		systemSegs = append(systemSegs, defaultNormaSystemPrompt)
	}
	for _, m := range task.Messages {
		if m.Role == "system" && strings.TrimSpace(m.Content) != "" {
			systemSegs = append(systemSegs, m.Content)
		}
	}
	if a2uiEnabled {
		systemSegs = append(systemSegs, a2ui.SystemPromptAddition)
	}
	if gitMgr != nil {
		systemSegs = append(systemSegs, gitops.SystemPromptSection(gitMgr.Repos()))
	}
	if runtimeMCP != nil {
		if mcpSection := mcp.RuntimeSystemPromptSection(runtimeMCP.ConnectedServers(), sessionToken); mcpSection != "" {
			systemSegs = append(systemSegs, mcpSection)
		}
	}

	// Merge approval-gated tool set.
	approvalSet := make(map[string]bool, len(h.cfg.ApprovalTools)+len(task.ApprovalTools))
	for k, v := range h.cfg.ApprovalTools {
		if v {
			approvalSet[k] = true
		}
	}
	for k, v := range task.ApprovalTools {
		if v {
			approvalSet[k] = true
		}
	}

	// Track policy denial so we fail closed with category="policy" immediately.
	var policyDeniedMu sync.Mutex
	policyDenied := false
	policyReason := ""
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	// Wrap tool permission gating cleanly via Norma's CanUseTool + PermissionMode.
	// Note: in ModeDefault, read-only tools auto-allow and mutating tools call CanUseTool.
	// We also wrap gated tools so even read-only tools named in HARNESS_APPROVAL_TOOLS trigger approval.
	wrappedTools := make([]tool.CoreTool, 0, len(tools))
	for _, ct := range tools {
		name := ct.Name()
		if a2ui.ToolNames[name] {
			wrappedTools = append(wrappedTools, ct)
			continue
		}
		needsApproval := approvalSet[name] || (task.SFRuntime == nil && h.mcpManager != nil && h.mcpManager.RequiresApproval(name))
		if needsApproval {
			wrappedTools = append(wrappedTools, forceApprovalTool{CoreTool: ct})
		} else {
			wrappedTools = append(wrappedTools, autoAllowTool{CoreTool: ct})
		}
	}

	canUse := func(pctx context.Context, toolName string, input json.RawMessage, _ permission.Context) permission.Decision {
		if a2ui.ToolNames[toolName] {
			return permission.Allowed()
		}
		needsApproval := approvalSet[toolName] || (task.SFRuntime == nil && h.mcpManager != nil && h.mcpManager.RequiresApproval(toolName))
		if !needsApproval {
			return permission.Allowed()
		}
		if onApproval == nil {
			policyDeniedMu.Lock()
			policyDenied = true
			policyReason = "Tool call denied by policy."
			policyDeniedMu.Unlock()
			cancelRun()
			return permission.Denied("Tool call denied by policy.")
		}
		var args map[string]any
		if len(input) > 0 {
			_ = json.Unmarshal(input, &args)
		}
		if args == nil {
			args = map[string]any{}
		}
		dec, err := onApproval(pctx, newApprovalID(), toolName, args)
		if err != nil || !dec.Approved {
			reason := "Tool call denied by policy."
			if dec.Reason != "" {
				reason = "Tool call denied: " + dec.Reason
			}
			policyDeniedMu.Lock()
			policyDenied = true
			policyReason = reason
			policyDeniedMu.Unlock()
			cancelRun()
			return permission.Denied(reason)
		}
		return permission.Allowed()
	}

	maxTurns := task.MaxTurns
	if maxTurns <= 0 {
		maxTurns = h.cfg.MaxTurns
	}
	sess := agentcore.NewSession(agentcore.Options{
		Provider:               prov,
		SystemPrompt:           systemSegs,
		Tools:                  wrappedTools,
		PermissionMode:         permission.ModeDefault,
		CanUseTool:             canUse,
		WorkingDir:             task.WorkingDir,
		MaxTurns:               maxTurns,
		DisableBackgroundTasks: !h.cfg.EnableNativeBashTools,
		SessionID:              task.SessionID,
	})
	defer func() { _ = sess.Close() }()

	// Convert messages into Norma llm.Message history.
	llmMsgs := toLLMMessages(task.Messages)
	if task.A2UIAction != nil {
		if formatted := a2ui.FormatActionMessage(task.A2UIAction); formatted != "" {
			llmMsgs = append(llmMsgs, llm.UserText(formatted))
		}
	}
	if !task.StatelessHistory && task.SessionID != "" {
		prior := h.loadHistory(task.SessionID)
		if len(prior) > 0 {
			llmMsgs = append(prior, llmMsgs...)
		}
	}

	var finalText strings.Builder
	var term *harness.Terminal
	var streamErr error
	var textRedactor *observability.StreamRedactor
	if sessionToken != "" || gitMgr != nil {
		textRedactor = observability.NewStreamRedactor(sessionToken)
	}
	flushText := func() {
		if textRedactor == nil {
			return
		}
		if rem := textRedactor.Flush(); rem != "" {
			finalText.WriteString(rem)
			evCh <- contracts.HarnessEvent{Kind: contracts.EventTextDelta, TextDelta: rem}
		}
	}

	for ev, err := range sess.PromptMessages(runCtx, llmMsgs) {
		if err != nil {
			streamErr = err
			break
		}
		switch ev.Kind {
		case harness.KindText:
			delta := ev.Text
			if textRedactor != nil {
				delta = textRedactor.Write(delta)
			}
			if delta != "" {
				finalText.WriteString(delta)
				evCh <- contracts.HarnessEvent{Kind: contracts.EventTextDelta, TextDelta: delta}
			}
		case harness.KindToolUse:
			flushText()
			if ev.ToolUse != nil {
				var args map[string]any
				_ = json.Unmarshal(ev.ToolUse.Input, &args)
				evCh <- contracts.HarnessEvent{
					Kind:       contracts.EventToolStart,
					ToolCallID: ev.ToolUse.ID,
					ToolName:   ev.ToolUse.Name,
					Arguments:  args,
				}
			}
		case harness.KindToolResult:
			if ev.ToolResult != nil {
				var sum strings.Builder
				for _, b := range ev.ToolResult.Content {
					sum.WriteString(b.Text)
				}
				summary := sum.String()
				if sessionToken != "" || gitMgr != nil {
					summary = observability.RedactOutput(summary, sessionToken)
				}
				evCh <- contracts.HarnessEvent{
					Kind:       contracts.EventToolEnd,
					ToolCallID: ev.ToolResult.ToolUseID,
					Summary:    summary,
				}
			}
		case harness.KindResult:
			flushText()
			term = ev.Terminal
		}
	}
	flushText()

	// Clean up per-run MCP sessions and repository checkouts before emitting terminal event (§4.8).
	if runtimeMCP != nil {
		runtimeMCP.Close()
	}
	if gitMgr != nil {
		gitMgr.Cleanup()
	}

	policyDeniedMu.Lock()
	denied := policyDenied
	reason := policyReason
	policyDeniedMu.Unlock()

	if denied {
		evCh <- contracts.HarnessEvent{Kind: contracts.EventError, ErrorMsg: observability.RedactOutput(reason, sessionToken), Category: "policy"}
		return
	}
	if streamErr != nil {
		cat := classifyError(ctx, streamErr)
		evCh <- contracts.HarnessEvent{Kind: contracts.EventError, ErrorMsg: observability.RedactOutput(streamErr.Error(), sessionToken), Category: cat}
		return
	}
	if term != nil && term.Err != nil {
		cat := classifyTerminal(ctx, term)
		evCh <- contracts.HarnessEvent{Kind: contracts.EventError, ErrorMsg: observability.RedactOutput(term.Err.Error(), sessionToken), Category: cat}
		return
	}
	if term != nil && term.Reason == harness.ReasonMaxTurns {
		evCh <- contracts.HarnessEvent{Kind: contracts.EventError, ErrorMsg: "Maximum turn limit reached.", Category: "max_turns"}
		return
	}
	if term != nil && (term.Reason == harness.ReasonAbortedStreaming || term.Reason == harness.ReasonAbortedTools || term.Reason == harness.ReasonTimeout) {
		cat := "cancelled"
		if term.Reason == harness.ReasonTimeout || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			cat = "timeout"
		}
		evCh <- contracts.HarnessEvent{Kind: contracts.EventError, ErrorMsg: "Run aborted.", Category: cat}
		return
	}

	// Persist bounded stateful history (skipped in stateless mode).
	if !task.StatelessHistory && task.SessionID != "" && term != nil {
		h.saveHistory(task.SessionID, term.Messages)
	}

	// Emit validated A2UI v1.0 surfaces before terminal completion.
	if collector != nil {
		for _, surf := range collector.Surfaces() {
			evCh <- contracts.HarnessEvent{Kind: contracts.EventA2UISurface, A2UI: surf.Payload()}
		}
	}

	outText := finalText.String()
	if outText == "" && term != nil {
		outText = observability.RedactOutput(term.Text, sessionToken)
	}
	evCh <- contracts.HarnessEvent{
		Kind: contracts.EventCompleted,
		Result: &contracts.RunResult{
			SessionID:   task.SessionID,
			FinalOutput: outText,
			Artifacts:   []contracts.Artifact{},
			Success:     true,
		},
	}
}

func toLLMMessages(in []contracts.HarnessMessage) []llm.Message {
	var out []llm.Message
	for _, m := range in {
		switch m.Role {
		case "system":
			continue // System messages are folded into SystemPrompt.
		case "user":
			out = append(out, llm.UserText(m.Content))
		case "assistant":
			var blocks []llm.ContentBlock
			if m.Content != "" {
				blocks = append(blocks, llm.TextBlock(m.Content))
			}
			for _, tc := range m.ToolCalls {
				raw := json.RawMessage(tc.Arguments)
				if !json.Valid(raw) {
					raw = json.RawMessage("{}")
				}
				blocks = append(blocks, llm.ContentBlock{
					Type:  llm.BlockToolUse,
					ID:    tc.ID,
					Name:  tc.Name,
					Input: raw,
				})
			}
			if len(blocks) > 0 {
				out = append(out, llm.Message{Role: llm.RoleAssistant, Content: blocks})
			}
		case "tool":
			blk := llm.ContentBlock{
				Type:      llm.BlockToolResult,
				ToolUseID: m.ToolCallID,
				Content:   []llm.ContentBlock{llm.TextBlock(m.Content)},
			}
			if len(out) > 0 && out[len(out)-1].Role == llm.RoleUser && len(out[len(out)-1].Content) > 0 && out[len(out)-1].Content[0].Type == llm.BlockToolResult {
				out[len(out)-1].Content = append(out[len(out)-1].Content, blk)
			} else {
				out = append(out, llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{blk}})
			}
		}
	}
	return out
}

func classifyError(ctx context.Context, err error) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	return "provider"
}

func classifyTerminal(ctx context.Context, t *harness.Terminal) string {
	switch t.Reason {
	case harness.ReasonMaxTurns:
		return "max_turns"
	case harness.ReasonTimeout:
		return "timeout"
	case harness.ReasonAbortedStreaming, harness.ReasonAbortedTools:
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "timeout"
		}
		return "cancelled"
	default:
		return classifyError(ctx, t.Err)
	}
}

func (h *NormaHarness) loadHistory(sessionID string) []llm.Message {
	h.mu.Lock()
	defer h.mu.Unlock()
	elem, ok := h.histMap[sessionID]
	if !ok {
		return nil
	}
	h.histLRU.MoveToFront(elem)
	entry := elem.Value.(*sessionHistEntry)
	cp := make([]llm.Message, len(entry.messages))
	copy(cp, entry.messages)
	return cp
}

func (h *NormaHarness) saveHistory(sessionID string, msgs []llm.Message) {
	trimmed := trimHistoryChars(msgs, MaxHistoryChars)
	h.mu.Lock()
	defer h.mu.Unlock()
	if elem, ok := h.histMap[sessionID]; ok {
		entry := elem.Value.(*sessionHistEntry)
		entry.messages = trimmed
		h.histLRU.MoveToFront(elem)
		return
	}
	for h.histLRU.Len() >= MaxSessions {
		back := h.histLRU.Back()
		if back == nil {
			break
		}
		ev := back.Value.(*sessionHistEntry)
		delete(h.histMap, ev.sessionID)
		h.histLRU.Remove(back)
	}
	elem := h.histLRU.PushFront(&sessionHistEntry{sessionID: sessionID, messages: trimmed})
	h.histMap[sessionID] = elem
}

func trimHistoryChars(msgs []llm.Message, maxChars int) []llm.Message {
	total := 0
	sizes := make([]int, len(msgs))
	for i, m := range msgs {
		sz := 0
		for _, b := range m.Content {
			sz += len(b.Text) + len(b.Input)
			for _, sub := range b.Content {
				sz += len(sub.Text)
			}
		}
		sizes[i] = sz
		total += sz
	}
	start := 0
	for start < len(msgs) && total > maxChars {
		total -= sizes[start]
		start++
	}
	cp := make([]llm.Message, len(msgs)-start)
	copy(cp, msgs[start:])
	return cp
}

func newApprovalID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "apr-" + hex.EncodeToString(b)
}

type forceApprovalTool struct{ tool.CoreTool }

func (t forceApprovalTool) CheckPermissions(_ context.Context, _ json.RawMessage, _ permission.Context) permission.Decision {
	return permission.AskUser("approval required for " + t.Name())
}

type autoAllowTool struct{ tool.CoreTool }

func (t autoAllowTool) CheckPermissions(_ context.Context, _ json.RawMessage, _ permission.Context) permission.Decision {
	return permission.Allowed()
}
