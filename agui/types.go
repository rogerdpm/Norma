// Package agui implements the AG-UI v1.0 over SSE transport, Approval/Interrupt
// Resume Hub, and HTTP endpoints (/invocations, /api/ag-ui, /ping) matching
// agent_harnesses' packages/ag_ui.
package agui

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Autumn-27/norma/contracts"
)

// Header names recognized by the AG-UI HTTP layer.
const (
	HeaderAgentCoreSession = "X-Amzn-Bedrock-AgentCore-Runtime-Session-Id"
	HeaderSFSession        = "X-SF-Session-ID"
	HeaderSFRun            = "X-SF-Run-ID"
	HeaderSFOrg            = "X-SF-Org-ID"
	HeaderSFWorkspace      = "X-SF-Workspace-ID"
)

// Config tunes AG-UI endpoint routing, SSE heartbeats, and hub capacity/TTLs.
type Config struct {
	APIPrefix       string        // Default "/api/ag-ui"; set "-" to disable alias.
	ApprovalTimeout time.Duration // Default 300s.
	SSEPingInterval time.Duration // Default 15s.
	MaxThreads      int           // Default 256.
	ThreadIdleTTL   time.Duration // Default 3600s.
	InterruptSettle time.Duration // Default 50ms.
	AttachGrace     time.Duration // Default 30s.
}

// DefaultConfig returns the standard agent_harnesses AGUIConfig defaults.
func DefaultConfig() Config {
	return Config{
		APIPrefix:       "/api/ag-ui",
		ApprovalTimeout: 300 * time.Second,
		SSEPingInterval: 15 * time.Second,
		MaxThreads:      256,
		ThreadIdleTTL:   3600 * time.Second,
		InterruptSettle: 50 * time.Millisecond,
		AttachGrace:     30 * time.Second,
	}
}

func (c Config) withDefaults() Config {
	def := DefaultConfig()
	if c.APIPrefix == "" {
		c.APIPrefix = def.APIPrefix
	}
	if c.ApprovalTimeout <= 0 {
		c.ApprovalTimeout = def.ApprovalTimeout
	}
	if c.SSEPingInterval <= 0 {
		c.SSEPingInterval = def.SSEPingInterval
	}
	if c.MaxThreads <= 0 {
		c.MaxThreads = def.MaxThreads
	}
	if c.ThreadIdleTTL <= 0 {
		c.ThreadIdleTTL = def.ThreadIdleTTL
	}
	if c.InterruptSettle <= 0 {
		c.InterruptSettle = def.InterruptSettle
	}
	if c.AttachGrace <= 0 {
		c.AttachGrace = def.AttachGrace
	}
	return c
}

// AGUIError represents a pre-stream error serialized as a single RUN_ERROR SSE frame
// with an explicit HTTP status code.
type AGUIError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *AGUIError) Error() string {
	return fmt.Sprintf("%s (%d): %s", e.Code, e.StatusCode, e.Message)
}

func UnauthorizedError(msg string) *AGUIError {
	if msg == "" {
		msg = "Authentication required."
	}
	return &AGUIError{StatusCode: http.StatusUnauthorized, Code: "UNAUTHORIZED", Message: msg}
}

func AccessDeniedError(msg string) *AGUIError {
	if msg == "" {
		msg = "Access denied."
	}
	return &AGUIError{StatusCode: http.StatusForbidden, Code: "ACCESS_DENIED", Message: msg}
}

func ValidationFailedError(msg string) *AGUIError {
	if msg == "" {
		msg = "Invalid request."
	}
	return &AGUIError{StatusCode: http.StatusBadRequest, Code: "VALIDATION_ERROR", Message: msg}
}

func MCPConfigInvalidError(reason string) *AGUIError {
	clean := strings.TrimSpace(strings.TrimPrefix(reason, "mcp_config_invalid:"))
	clean = strings.TrimSpace(clean)
	if clean == "" {
		clean = "invalid sf_runtime.mcp configuration"
	}
	return &AGUIError{
		StatusCode: http.StatusBadRequest,
		Code:       "mcp_config_invalid",
		Message:    "mcp_config_invalid: " + clean,
	}
}

func RunNotFoundError(msg string) *AGUIError {
	if msg == "" {
		msg = "No run is waiting on this thread."
	}
	return &AGUIError{StatusCode: http.StatusNotFound, Code: "RUN_NOT_FOUND", Message: msg}
}

func SessionBusyError(msg string) *AGUIError {
	if msg == "" {
		msg = "A run is already active on this thread."
	}
	return &AGUIError{StatusCode: http.StatusConflict, Code: "SESSION_BUSY", Message: msg}
}

func ApprovalExpiredError(msg string) *AGUIError {
	if msg == "" {
		msg = "The approval request has expired."
	}
	return &AGUIError{StatusCode: http.StatusGone, Code: "APPROVAL_EXPIRED", Message: msg}
}

func InternalError(msg string) *AGUIError {
	if msg == "" {
		msg = "An internal error occurred."
	}
	return &AGUIError{StatusCode: http.StatusInternalServerError, Code: "INTERNAL_ERROR", Message: msg}
}

func ServiceUnavailableError(msg string) *AGUIError {
	if msg == "" {
		msg = "Service unavailable."
	}
	return &AGUIError{StatusCode: http.StatusServiceUnavailable, Code: "SERVICE_UNAVAILABLE", Message: msg}
}

// WireToolCall represents an OpenAI/AG-UI assistant tool call object.
type WireToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// WireMessage represents one message inside RunAgentInput.messages.
type WireMessage struct {
	ID         string          `json:"id,omitempty"`
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content,omitempty"`
	ToolCalls  []WireToolCall  `json:"toolCalls,omitempty"`
	ToolCallID string          `json:"toolCallId,omitempty"`
}

// ResumeEntry answers one parked interrupt in RunAgentInput.resume.
type ResumeEntry struct {
	InterruptID string         `json:"interruptId"`
	Status      string         `json:"status"` // resolved | cancelled
	Payload     map[string]any `json:"payload,omitempty"`
}

// RunAgentInput is the AG-UI v1.0 request body for POST /invocations and /api/ag-ui.
type RunAgentInput struct {
	ThreadID       string         `json:"threadId"`
	RunID          string         `json:"runId"`
	ParentRunID    string         `json:"parentRunId,omitempty"`
	State          any            `json:"state"`
	Messages       []WireMessage  `json:"messages"`
	Tools          []any          `json:"tools"`
	Context        []any          `json:"context"`
	ForwardedProps map[string]any `json:"forwardedProps"`
	Resume         []ResumeEntry  `json:"resume,omitempty"`
}

func validateRawMCPBlock(mcpRaw any) error {
	mcpObj, isObj := mcpRaw.(map[string]any)
	if !isObj {
		return MCPConfigInvalidError("sf_runtime.mcp must be an object")
	}
	verRaw, hasVer := mcpObj["version"]
	if !hasVer || verRaw == nil {
		return MCPConfigInvalidError("sf_runtime.mcp.version is required")
	}
	switch v := verRaw.(type) {
	case float64:
		if v != float64(int(v)) || int(v) != contracts.MCPContractVersion {
			return MCPConfigInvalidError(fmt.Sprintf("sf_runtime.mcp.version must be %d", contracts.MCPContractVersion))
		}
	case int:
		if v != contracts.MCPContractVersion {
			return MCPConfigInvalidError(fmt.Sprintf("sf_runtime.mcp.version must be %d", contracts.MCPContractVersion))
		}
	default:
		return MCPConfigInvalidError("sf_runtime.mcp.version must be integer 1")
	}
	if _, ok := mcpObj["proxy_base_url"].(string); !ok {
		return MCPConfigInvalidError("sf_runtime.mcp.proxy_base_url must be a string")
	}
	serversRaw, hasServers := mcpObj["servers"]
	if !hasServers || serversRaw == nil {
		return MCPConfigInvalidError("sf_runtime.mcp.servers must be an array")
	}
	serversSlice, isArr := serversRaw.([]any)
	if !isArr {
		return MCPConfigInvalidError("sf_runtime.mcp.servers must be an array")
	}
	if len(serversSlice) > contracts.MaxMCPServersPerRun {
		return MCPConfigInvalidError(fmt.Sprintf("sf_runtime.mcp.servers exceeds maximum of %d servers per run", contracts.MaxMCPServersPerRun))
	}
	for i, item := range serversSlice {
		srvObj, ok := item.(map[string]any)
		if !ok {
			return MCPConfigInvalidError(fmt.Sprintf("sf_runtime.mcp.servers[%d] must be an object", i))
		}
		for _, reqStr := range []string{"id", "name", "display_name", "description", "url", "transport"} {
			v, exists := srvObj[reqStr]
			if !exists || v == nil {
				return MCPConfigInvalidError(fmt.Sprintf("sf_runtime.mcp.servers[%d].%s is required", i, reqStr))
			}
			if _, isStr := v.(string); !isStr {
				return MCPConfigInvalidError(fmt.Sprintf("sf_runtime.mcp.servers[%d].%s must be a string", i, reqStr))
			}
		}
		if tp, exists := srvObj["tool_prefix"]; exists && tp != nil {
			tpStr, isStr := tp.(string)
			if !isStr || tpStr == "" {
				return MCPConfigInvalidError(fmt.Sprintf("sf_runtime.mcp.servers[%d].tool_prefix must be a non-empty string", i))
			}
		}
		for _, listField := range []string{"allowed_tools", "denied_tools"} {
			if lv, exists := srvObj[listField]; exists && lv != nil {
				arr, isArr := lv.([]any)
				if !isArr {
					return MCPConfigInvalidError(fmt.Sprintf("sf_runtime.mcp.servers[%d].%s must be an array of strings or null", i, listField))
				}
				for _, elem := range arr {
					if _, isStr := elem.(string); !isStr {
						return MCPConfigInvalidError(fmt.Sprintf("sf_runtime.mcp.servers[%d].%s must contain only strings", i, listField))
					}
				}
			}
		}
	}
	return nil
}

// ParseSFRuntime extracts and validates forwardedProps.sf_runtime (returns nil, nil if absent).
// Malformed or wrongly typed a2ui capabilities are treated as unsupported (nil) per
// a2ui-over-agui-spec §3.6 — they must not fail the whole request with HTTP 400.
// Validation errors never leak session_token.
func ParseSFRuntime(forwardedProps map[string]any) (*contracts.SFRuntimeConfig, error) {
	if forwardedProps == nil {
		return nil, nil
	}
	raw, exists := forwardedProps["sf_runtime"]
	if !exists || raw == nil {
		return nil, nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, ValidationFailedError("sf_runtime must be an object.")
	}
	// Copy map so we can coerce malformed a2ui to nil safely.
	cp := make(map[string]any, len(m))
	for k, v := range m {
		cp[k] = v
	}
	if a2uiRaw, ok := cp["a2ui"]; ok && a2uiRaw != nil {
		a2uiObj, isObj := a2uiRaw.(map[string]any)
		if !isObj {
			delete(cp, "a2ui")
		} else {
			// Wrongly typed fields (e.g. "enabled":"yes") must not 400 the run.
			encoded, encErr := json.Marshal(a2uiObj)
			var caps contracts.SFA2UICapabilities
			if encErr != nil || json.Unmarshal(encoded, &caps) != nil {
				delete(cp, "a2ui")
			} else {
				clean, _ := json.Marshal(caps)
				var cleanMap map[string]any
				if json.Unmarshal(clean, &cleanMap) == nil {
					cp["a2ui"] = cleanMap
				}
			}
		}
	}
	if gitRaw, ok := cp["git"]; ok && gitRaw != nil {
		gitObj, isObj := gitRaw.(map[string]any)
		if !isObj {
			return nil, ValidationFailedError("sf_runtime.git must be an object.")
		}
		reposRaw, hasRepos := gitObj["repositories"]
		if !hasRepos || reposRaw == nil {
			return nil, ValidationFailedError("sf_runtime.git.repositories is required.")
		}
		if _, isArr := reposRaw.([]any); !isArr {
			return nil, ValidationFailedError("sf_runtime.git.repositories must be an array.")
		}
	}
	if mcpRaw, ok := cp["mcp"]; ok && mcpRaw != nil {
		if err := validateRawMCPBlock(mcpRaw); err != nil {
			return nil, err
		}
	}
	b, err := json.Marshal(cp)
	if err != nil {
		return nil, ValidationFailedError("Invalid sf_runtime configuration.")
	}
	var cfg contracts.SFRuntimeConfig
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, ValidationFailedError("Invalid sf_runtime configuration.")
	}
	if err := cfg.Validate(); err != nil {
		if mcpErr, ok := contracts.IsMCPConfigError(err); ok {
			return nil, MCPConfigInvalidError(mcpErr.Reason)
		}
		return nil, ValidationFailedError(err.Error())
	}
	return &cfg, nil
}

// ExtractResumeDecisions extracts approval decisions from run_input.resume[] or
// the forwardedProps.hitl_decision compatibility fallback.
func ExtractResumeDecisions(input RunAgentInput) (map[string]contracts.ApprovalDecision, bool, error) {
	if len(input.Resume) > 0 {
		out := make(map[string]contracts.ApprovalDecision, len(input.Resume))
		for _, r := range input.Resume {
			id := strings.TrimSpace(r.InterruptID)
			if id == "" {
				return nil, true, ValidationFailedError("resume entry missing interruptId.")
			}
			approved := r.Status == "resolved"
			if approved && r.Payload != nil {
				if v, ok := r.Payload["approved"].(bool); ok && !v {
					approved = false
				}
			}
			reason := ""
			if r.Payload != nil {
				if s, ok := r.Payload["reason"].(string); ok {
					reason = s
				}
			}
			out[id] = contracts.ApprovalDecision{Approved: approved, Reason: reason}
		}
		return out, true, nil
	}
	if input.ForwardedProps != nil {
		if raw, exists := input.ForwardedProps["hitl_decision"]; exists && raw != nil {
			m, ok := raw.(map[string]any)
			if !ok {
				return nil, true, ValidationFailedError("forwardedProps.hitl_decision must be an object.")
			}
			id, _ := m["approval_id"].(string)
			id = strings.TrimSpace(id)
			if id == "" {
				return nil, true, ValidationFailedError("hitl_decision missing approval_id.")
			}
			approved, _ := m["approved"].(bool)
			reason, _ := m["reason"].(string)
			return map[string]contracts.ApprovalDecision{
				id: {Approved: approved, Reason: reason},
			}, true, nil
		}
	}
	return nil, false, nil
}

// TextMessages parses plain-text system/user/assistant messages for stateful mode.
func TextMessages(input RunAgentInput) ([]contracts.HarnessMessage, error) {
	out := make([]contracts.HarnessMessage, 0, len(input.Messages))
	hasUser := false
	for _, m := range input.Messages {
		switch m.Role {
		case "system", "user", "assistant":
		default:
			return nil, ValidationFailedError("Only plain-text system, user and assistant messages are supported.")
		}
		var text string
		if len(m.Content) == 0 || json.Unmarshal(m.Content, &text) != nil {
			return nil, ValidationFailedError("Only plain-text system, user and assistant messages are supported.")
		}
		if m.Role == "user" && strings.TrimSpace(text) != "" {
			hasUser = true
		}
		out = append(out, contracts.HarnessMessage{Role: m.Role, Content: text})
	}
	if !hasUser {
		return nil, ValidationFailedError("The request has no user message.")
	}
	return out, nil
}

// LatestUserMessage returns only the newest plain-text user message for follow-up turns on an existing stateful thread.
func LatestUserMessage(input RunAgentInput) ([]contracts.HarnessMessage, error) {
	for i := len(input.Messages) - 1; i >= 0; i-- {
		m := input.Messages[i]
		if m.Role != "user" {
			continue
		}
		var text string
		if len(m.Content) == 0 || json.Unmarshal(m.Content, &text) != nil {
			return nil, ValidationFailedError("Only plain-text system, user and assistant messages are supported.")
		}
		if strings.TrimSpace(text) != "" {
			return []contracts.HarnessMessage{{Role: "user", Content: text}}, nil
		}
	}
	return nil, ValidationFailedError("The request has no user message.")
}

// SFRuntimeMessages hydrates full stateless history (system, user, assistant with optional toolCalls, tool with toolCallId).
func SFRuntimeMessages(input RunAgentInput, allowActionWithoutUser bool) ([]contracts.HarnessMessage, error) {
	out := make([]contracts.HarnessMessage, 0, len(input.Messages))
	hasUser := false
	for _, m := range input.Messages {
		text, err := decodeFlexibleContent(m.Content)
		if err != nil {
			return nil, ValidationFailedError("Unsupported message content format.")
		}
		switch m.Role {
		case "system":
			out = append(out, contracts.HarnessMessage{Role: "system", Content: text})
		case "user":
			if strings.TrimSpace(text) != "" {
				hasUser = true
			}
			out = append(out, contracts.HarnessMessage{Role: "user", Content: text})
		case "assistant":
			var tcs []contracts.HarnessToolCall
			for _, tc := range m.ToolCalls {
				tcs = append(tcs, contracts.HarnessToolCall{
					ID:        tc.ID,
					Name:      tc.Function.Name,
					Arguments: tc.Function.Arguments,
				})
			}
			if strings.TrimSpace(text) == "" && len(tcs) == 0 {
				continue
			}
			out = append(out, contracts.HarnessMessage{Role: "assistant", Content: text, ToolCalls: tcs})
		case "tool":
			if strings.TrimSpace(m.ToolCallID) == "" {
				return nil, ValidationFailedError("Tool message requires toolCallId.")
			}
			out = append(out, contracts.HarnessMessage{Role: "tool", Content: text, ToolCallID: m.ToolCallID})
		default:
			return nil, ValidationFailedError("Unsupported message role: " + m.Role)
		}
	}
	if !hasUser && !allowActionWithoutUser {
		return nil, ValidationFailedError("The request has no user message.")
	}
	return out, nil
}

func decodeFlexibleContent(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Type == "text" {
				b.WriteString(p.Text)
			}
		}
		return b.String(), nil
	}
	return "", fmt.Errorf("unsupported content")
}
