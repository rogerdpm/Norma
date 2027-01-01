// Package contracts defines provider-neutral types and interfaces shared across
// Norma's HTTP harness service, AG-UI/A2UI adapters, sandbox backends, and runtime.
// It has zero dependencies on any LLM provider SDK or HTTP framework.
package contracts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

// RunStatus enumerates the canonical lifecycle states of an agent run.
type RunStatus string

const (
	StatusQueued             RunStatus = "queued"
	StatusRunning            RunStatus = "running"
	StatusWaitingForTool     RunStatus = "waiting_for_tool"
	StatusWaitingForApproval RunStatus = "waiting_for_approval"
	StatusSuspended          RunStatus = "suspended"
	StatusCompleted          RunStatus = "completed"
	StatusFailed             RunStatus = "failed"
	StatusCancelled          RunStatus = "cancelled"
	StatusTimedOut           RunStatus = "timed_out"
)

// IsTerminal reports whether s is a final run state.
func (s RunStatus) IsTerminal() bool {
	switch s {
	case StatusCompleted, StatusFailed, StatusCancelled, StatusTimedOut:
		return true
	default:
		return false
	}
}

// ErrorEnvelope is the structured REST error payload returned inside {"detail": ...}.
type ErrorEnvelope struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
	Category  string `json:"category"`
}

// ContentPart is one canonical message content part.
type ContentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// CanonicalMessage is one message in a REST RunRequest.
type CanonicalMessage struct {
	Role    string        `json:"role"`
	Content []ContentPart `json:"content"`
}

// RunRequest is the canonical payload for POST /v1/runs.
type RunRequest struct {
	AgentID        string             `json:"agent_id"`
	RunID          string             `json:"run_id"`
	SessionID      string             `json:"session_id"`
	IdempotencyKey string             `json:"idempotency_key"`
	Messages       []CanonicalMessage `json:"messages"`
}

// Validate enforces the canonical RunRequest contract (non-blank IDs, valid roles,
// non-empty text parts, and at least one user message).
func (r *RunRequest) Validate() error {
	if strings.TrimSpace(r.AgentID) == "" {
		return errors.New("agent_id must not be blank")
	}
	if strings.TrimSpace(r.RunID) == "" {
		return errors.New("run_id must not be blank")
	}
	if strings.TrimSpace(r.SessionID) == "" {
		return errors.New("session_id must not be blank")
	}
	if strings.TrimSpace(r.IdempotencyKey) == "" {
		return errors.New("idempotency_key must not be blank")
	}
	if len(r.Messages) == 0 {
		return errors.New("messages must contain at least one user message")
	}
	hasUser := false
	for i, m := range r.Messages {
		switch m.Role {
		case "system", "user", "assistant":
		default:
			return fmt.Errorf("messages[%d]: invalid role %q", i, m.Role)
		}
		if len(m.Content) == 0 {
			return fmt.Errorf("messages[%d]: content must not be empty", i)
		}
		for j, p := range m.Content {
			if p.Type != "text" {
				return fmt.Errorf("messages[%d].content[%d]: unsupported type %q", i, j, p.Type)
			}
			if strings.TrimSpace(p.Text) == "" {
				return fmt.Errorf("messages[%d].content[%d]: text must not be blank", i, j)
			}
		}
		if m.Role == "user" {
			hasUser = true
		}
	}
	if !hasUser {
		return errors.New("messages must contain at least one user message")
	}
	return nil
}

// Artifact represents a file or structured artifact produced by a run.
type Artifact struct {
	ArtifactID string         `json:"artifact_id"`
	Kind       string         `json:"kind"`
	Path       string         `json:"path"`
	MimeType   string         `json:"mime_type"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	Summary    string         `json:"summary"`
}

// RunResult is the terminal output payload embedded in GET /v1/runs/{run_id}.
type RunResult struct {
	SessionID        string         `json:"session_id"`
	FinalOutput      string         `json:"final_output"`
	StructuredOutput map[string]any `json:"structured_output,omitempty"`
	Artifacts        []Artifact     `json:"artifacts"`
	Success          bool           `json:"success"`
}

// RunResponse is the response model for /v1/runs endpoints.
type RunResponse struct {
	RunID         string     `json:"run_id"`
	SessionID     string     `json:"session_id"`
	Status        RunStatus  `json:"status"`
	Result        *RunResult `json:"result,omitempty"`
	ErrorCategory string     `json:"error_category,omitempty"`
}

// AuthorizationContext carries verified caller identity and scoping metadata.
type AuthorizationContext struct {
	TenantID    string
	PrincipalID string
	SessionID   string
	RunID       string
	OrgID       string
	WorkspaceID string
	AuthMode    string // "service_token" | "test"
}

// PolicyDecision is the harness-level tool execution policy verdict.
type PolicyDecision string

const (
	PolicyAllow           PolicyDecision = "allow"
	PolicyDeny            PolicyDecision = "deny"
	PolicyRequireApproval PolicyDecision = "require_approval"
)

// ApprovalDecision is the outcome of a human-in-the-loop approval request.
type ApprovalDecision struct {
	Approved bool
	Reason   string
}

// ApprovalFunc blocks until a human/caller approves or rejects a gated tool call.
type ApprovalFunc func(ctx context.Context, approvalID, toolName string, arguments map[string]any) (ApprovalDecision, error)

// HarnessToolCall represents an assistant tool call in replayed stateless history.
type HarnessToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // JSON string
}

// HarnessMessage is a normalized conversation message passed to an AgentHarness.
type HarnessMessage struct {
	Role       string            `json:"role"` // system | user | assistant | tool
	Content    string            `json:"content"`
	ToolCalls  []HarnessToolCall `json:"tool_calls,omitempty"`
	ToolCallID string            `json:"tool_call_id,omitempty"`
}

// SFA2UICapabilities carries the negotiated A2UI capabilities from forwardedProps.sf_runtime.a2ui.
type SFA2UICapabilities struct {
	Enabled    bool     `json:"enabled"`
	Versions   []string `json:"versions,omitempty"`
	CatalogIDs []string `json:"catalog_ids,omitempty"`
	Components []string `json:"components"` // nil = default all 9; empty slice = none allowed
}

// SFRuntimeConfig carries per-run Software Factory gateway & session configuration.
type SFRuntimeConfig struct {
	OrgID            string              `json:"org_id,omitempty"`
	WorkspaceID      string              `json:"workspace_id,omitempty"`
	SessionID        string              `json:"session_id"`
	TemplateID       string              `json:"template_id,omitempty"`
	TemplateVersion  *int                `json:"template_version,omitempty"`
	Harness          string              `json:"harness,omitempty"`
	Model            string              `json:"model"`
	Instructions     string              `json:"instructions,omitempty"`
	GatewayBaseURL   string              `json:"gateway_base_url"`
	SessionToken     string              `json:"session_token"`
	StatelessHistory bool                `json:"stateless_history,omitempty"`
	A2UI             *SFA2UICapabilities `json:"a2ui,omitempty"`
	Git              *SFGitConfig        `json:"git,omitempty"`
	MCP              *SFMCPConfig        `json:"mcp,omitempty"`
}

// Validate checks required SFRuntimeConfig fields without ever returning SessionToken in errors.
func (c *SFRuntimeConfig) Validate() error {
	if strings.TrimSpace(c.SessionID) == "" {
		return errors.New("sf_runtime.session_id is required")
	}
	if strings.TrimSpace(c.Model) == "" {
		return errors.New("sf_runtime.model is required")
	}
	if strings.TrimSpace(c.SessionToken) == "" {
		return errors.New("sf_runtime.session_token is required")
	}
	rawURL := strings.TrimSpace(c.GatewayBaseURL)
	if rawURL == "" {
		return errors.New("sf_runtime.gateway_base_url is required")
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("sf_runtime.gateway_base_url must be a valid http(s) URL")
	}
	if c.Git != nil {
		if err := c.Git.Validate(); err != nil {
			return err
		}
	}
	if c.MCP != nil {
		if err := c.MCP.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// A2UIV1Enabled reports whether A2UI v1.0 is negotiated for this run.
func (c *SFRuntimeConfig) A2UIV1Enabled() bool {
	return c != nil && c.A2UI != nil && c.A2UI.Enabled && slices.Contains(c.A2UI.Versions, "1.0")
}

// String redacts SessionToken so it cannot leak into logs or formatting.
func (c SFRuntimeConfig) String() string {
	return fmt.Sprintf("SFRuntimeConfig{session_id=%q model=%q gateway=%q stateless=%v}", c.SessionID, c.Model, c.GatewayBaseURL, c.StatelessHistory)
}

// SFA2UIUserAction represents forwardedProps.a2uiAction.userAction.
type SFA2UIUserAction struct {
	Name              string         `json:"name"`
	SurfaceID         string         `json:"surfaceId"`
	SourceComponentID string         `json:"sourceComponentId"`
	Timestamp         string         `json:"timestamp,omitempty"`
	UserMessage       string         `json:"userMessage,omitempty"`
	Context           map[string]any `json:"context,omitempty"`
}

// SFA2UIAction represents forwardedProps.a2uiAction.
type SFA2UIAction struct {
	UserAction SFA2UIUserAction `json:"userAction"`
	DataModel  map[string]any   `json:"dataModel,omitempty"`
}

// HarnessTask is the normalized input passed to an AgentHarness execution.
type HarnessTask struct {
	RunID            string
	SessionID        string
	TenantID         string
	PrincipalID      string
	WorkingDir       string
	Messages         []HarnessMessage
	SystemPrompt     string
	MaxTurns         int
	Timeout          time.Duration
	StatelessHistory bool
	SFRuntime        *SFRuntimeConfig
	A2UIAction       *SFA2UIAction
	ApprovalTools    map[string]bool
	Metadata         map[string]any
}

// HarnessEventKind enumerates normalized events emitted by an AgentHarness.
type HarnessEventKind string

const (
	EventTextDelta        HarnessEventKind = "text_delta"
	EventToolStart        HarnessEventKind = "tool_start"
	EventToolEnd          HarnessEventKind = "tool_end"
	EventApprovalRequired HarnessEventKind = "approval_required"
	EventA2UISurface      HarnessEventKind = "a2ui_surface"
	EventCompleted        HarnessEventKind = "completed"
	EventError            HarnessEventKind = "error"
)

// HarnessEvent is one normalized streaming event from an AgentHarness.
type HarnessEvent struct {
	Kind       HarnessEventKind
	TextDelta  string
	ToolCallID string
	ToolName   string
	Arguments  map[string]any
	Summary    string
	A2UI       map[string]any
	Result     *RunResult
	ErrorMsg   string
	Category   string // provider | policy | max_turns | timeout | cancelled | capability | internal
	Metadata   map[string]any
}

// AgentHarness is the provider-neutral execution interface used by RunManager and AGUIHub.
type AgentHarness interface {
	Start(ctx context.Context, task HarnessTask, onApproval ApprovalFunc) (<-chan HarnessEvent, error)
	Cancel(runID string) error
}

// IsolationLevel classifies a sandbox backend's isolation boundary.
type IsolationLevel string

const (
	IsolationPath      IsolationLevel = "path"
	IsolationContainer IsolationLevel = "container"
	IsolationMicroVM   IsolationLevel = "microvm"
)

// SandboxConfig configures a sandbox backend.
type SandboxConfig struct {
	Backend       string         `json:"backend"`
	WorkspaceRoot string         `json:"workspace_root"`
	Options       map[string]any `json:"options,omitempty"`
}

// SandboxSpec describes a sandbox to provision.
type SandboxSpec struct {
	SandboxID   string            `json:"sandbox_id"`
	TenantID    string            `json:"tenant_id"`
	SessionID   string            `json:"session_id"`
	RunID       string            `json:"run_id"`
	HostWorkdir string            `json:"host_workdir,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Metadata    map[string]any    `json:"metadata,omitempty"`
}

// SandboxHandle identifies a provisioned sandbox instance.
type SandboxHandle struct {
	SandboxID   string         `json:"sandbox_id"`
	Backend     string         `json:"backend"`
	WorkingDir  string         `json:"working_dir"`
	Isolation   IsolationLevel `json:"isolation"`
	ContainerID string         `json:"container_id,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
}

// SandboxExecResult holds the result of a command executed inside a sandbox.
type SandboxExecResult struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	TimedOut bool   `json:"timed_out"`
}

// DecodeStrictJSON decodes JSON while rejecting unknown fields (matching Pydantic extra="forbid").
func DecodeStrictJSON(data []byte, dst any) error {
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}
