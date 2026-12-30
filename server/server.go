// Package server wires Norma's HTTP harness service exposing the exact REST,
// health, AgentCore /ping, and AG-UI v1.0 / A2UI v1.0 SSE surface of
// rogerdpm/agent_harnesses.
package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/Autumn-27/norma/agui"
	"github.com/Autumn-27/norma/contracts"
	"github.com/Autumn-27/norma/observability"
	"github.com/Autumn-27/norma/runtime"
	"github.com/Autumn-27/norma/sandbox"
)

const maxRESTBodyBytes = 4 << 20 // 4 MiB

// Options configures a Server instance.
type Options struct {
	Config       runtime.Config
	Harness      contracts.AgentHarness
	Workspace    *sandbox.WorkspaceManager
	AGUIConfig   agui.Config
	Metrics      *observability.Metrics
	SeedFixtures bool
}

// Server is the HTTP composition root for the Norma agent harness.
type Server struct {
	cfg        runtime.Config
	identity   *runtime.IdentityProvider
	ownership  *runtime.OwnershipStore
	runManager *runtime.RunManager
	workspace  *sandbox.WorkspaceManager
	aguiHub    *agui.Hub
	metrics    *observability.Metrics
	mux        *http.ServeMux
}

// New constructs a Server with all REST, health, and AG-UI routes mounted.
func New(opts Options) (*Server, error) {
	cfg := opts.Config
	ws := opts.Workspace
	if ws == nil {
		backend, err := sandbox.NewBackend(cfg.SandboxBackend, cfg.WorkspaceRoot)
		if err != nil {
			return nil, err
		}
		ws, err = sandbox.NewWorkspaceManager(cfg.WorkspaceRoot, backend)
		if err != nil {
			return nil, err
		}
	}
	h := opts.Harness
	if h == nil {
		h = runtime.NewNormaHarness(cfg, nil)
	}
	metrics := opts.Metrics
	if metrics == nil {
		metrics = observability.NewMetrics()
	}
	aguiCfg := opts.AGUIConfig
	if aguiCfg.APIPrefix == "" {
		aguiCfg = agui.DefaultConfig()
	}

	s := &Server{
		cfg:        cfg,
		identity:   runtime.NewIdentityProvider(cfg),
		ownership:  runtime.NewOwnershipStore(opts.SeedFixtures),
		runManager: runtime.NewRunManager(h, metrics),
		workspace:  ws,
		aguiHub:    agui.NewHub(h, aguiCfg),
		metrics:    metrics,
		mux:        http.NewServeMux(),
	}
	s.registerRoutes(aguiCfg)
	return s, nil
}

// Handler returns the http.Handler for the server.
func (s *Server) Handler() http.Handler { return s.mux }

// Hub returns the underlying AG-UI Hub.
func (s *Server) Hub() *agui.Hub { return s.aguiHub }

// Metrics returns the server's bounded Metrics registry.
func (s *Server) Metrics() *observability.Metrics { return s.metrics }

func (s *Server) registerRoutes(aguiCfg agui.Config) {
	s.mux.HandleFunc("GET /health/live", s.handleHealthLive)
	s.mux.HandleFunc("GET /health/ready", s.handleHealthReady)
	s.mux.HandleFunc("POST /v1/runs", s.handleCreateRun)
	s.mux.HandleFunc("GET /v1/runs/{run_id}", s.handleGetRun)
	s.mux.HandleFunc("POST /v1/runs/{run_id}/cancel", s.handleCancelRun)
	s.mux.HandleFunc("GET /v1/sessions/{session_id}", s.handleGetSession)
	s.mux.HandleFunc("POST /v1/sessions/{session_id}/checkpoints", s.handleCreateCheckpoint)

	agui.Mount(s.mux, s.aguiHub, aguiCfg, agui.MountDeps{
		ResolvePrincipal: s.resolveAGUIPrincipal,
		BuildTask:        s.buildAGUITask,
	})
}

func (s *Server) handleHealthLive(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleHealthReady(w http.ResponseWriter, _ *http.Request) {
	if !s.cfg.IsReady() {
		writeEnvelopeError(w, http.StatusServiceUnavailable, contracts.ErrorEnvelope{
			Code:      "not_ready",
			Message:   "Configure a provider model and workspace root.",
			Retryable: false,
			Category:  "configuration",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) handleCreateRun(w http.ResponseWriter, r *http.Request) {
	authCtx, ok := s.authenticateREST(w, r)
	if !ok {
		return
	}
	// Reject blank explicit X-Session-ID header if sent.
	if raw, has := r.Header["X-Session-Id"]; has && len(raw) > 0 && strings.TrimSpace(raw[0]) == "" {
		writeDetailError(w, http.StatusForbidden, "access denied")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxRESTBodyBytes+1))
	if err != nil || len(body) > maxRESTBodyBytes {
		writeDetailError(w, http.StatusUnprocessableEntity, "invalid request body")
		return
	}
	var req contracts.RunRequest
	if err := contracts.DecodeStrictJSON(body, &req); err != nil {
		writeDetailError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err := req.Validate(); err != nil {
		writeDetailError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	if !s.cfg.IsReady() {
		writeEnvelopeError(w, http.StatusServiceUnavailable, contracts.ErrorEnvelope{
			Code:      "not_ready",
			Message:   "Configure a provider model and workspace root.",
			Retryable: false,
			Category:  "configuration",
		})
		return
	}

	if err := s.ownership.RegisterRun(authCtx, req.RunID, req.SessionID); err != nil {
		switch {
		case errors.Is(err, runtime.ErrAccessDenied):
			writeDetailError(w, http.StatusForbidden, "access denied")
		case errors.Is(err, runtime.ErrRunCollision):
			writeDetailError(w, http.StatusConflict, "run ID collision")
		case errors.Is(err, runtime.ErrNamespaceCollision):
			writeDetailError(w, http.StatusConflict, "run/session ID namespace collision")
		case errors.Is(err, runtime.ErrSessionCollision):
			writeDetailError(w, http.StatusConflict, "session ID collision")
		default:
			writeDetailError(w, http.StatusConflict, err.Error())
		}
		return
	}

	workDir, err := s.workspace.RootFor(authCtx.TenantID, req.SessionID, req.RunID)
	if err != nil {
		s.ownership.ReleaseRun(req.RunID)
		writeDetailError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	msgs := make([]contracts.HarnessMessage, 0, len(req.Messages))
	for _, m := range req.Messages {
		var b strings.Builder
		for _, p := range m.Content {
			b.WriteString(p.Text)
		}
		msgs = append(msgs, contracts.HarnessMessage{Role: m.Role, Content: b.String()})
	}

	task := contracts.HarnessTask{
		RunID:         req.RunID,
		SessionID:     req.SessionID,
		TenantID:      authCtx.TenantID,
		PrincipalID:   authCtx.PrincipalID,
		WorkingDir:    workDir,
		Messages:      msgs,
		MaxTurns:      s.cfg.MaxTurns,
		Timeout:       s.cfg.DefaultTimeout(),
		ApprovalTools: s.cfg.ApprovalTools,
	}

	resp, err := s.runManager.Start(task)
	if err != nil {
		s.ownership.ReleaseRun(req.RunID)
		if errors.Is(err, runtime.ErrRunExists) {
			writeEnvelopeError(w, http.StatusConflict, contracts.ErrorEnvelope{
				Code:      "run_collision",
				Message:   "Run already exists.",
				Retryable: false,
				Category:  "conflict",
			})
			return
		}
		writeEnvelopeError(w, http.StatusServiceUnavailable, contracts.ErrorEnvelope{
			Code:      "run_start_failed",
			Message:   "Run could not be started.",
			Retryable: false,
			Category:  "runtime",
		})
		return
	}
	writeJSON(w, http.StatusAccepted, resp)
}

func (s *Server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	authCtx, ok := s.authenticateREST(w, r)
	if !ok {
		return
	}
	runID := r.PathValue("run_id")
	exists, allowed := s.ownership.AuthorizeRun(authCtx, runID)
	if exists && !allowed {
		writeDetailError(w, http.StatusForbidden, "access denied")
		return
	}
	if !exists {
		writeEnvelopeError(w, http.StatusNotFound, contracts.ErrorEnvelope{
			Code:      "run_not_found",
			Message:   "Run was not found.",
			Retryable: false,
			Category:  "not_found",
		})
		return
	}
	resp, err := s.runManager.Get(runID, true)
	if err != nil {
		writeEnvelopeError(w, http.StatusNotFound, contracts.ErrorEnvelope{
			Code:      "run_not_found",
			Message:   "Run was not found.",
			Retryable: false,
			Category:  "not_found",
		})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleCancelRun(w http.ResponseWriter, r *http.Request) {
	authCtx, ok := s.authenticateREST(w, r)
	if !ok {
		return
	}
	runID := r.PathValue("run_id")
	exists, allowed := s.ownership.AuthorizeRun(authCtx, runID)
	if exists && !allowed {
		writeDetailError(w, http.StatusForbidden, "access denied")
		return
	}
	if !exists {
		writeEnvelopeError(w, http.StatusNotFound, contracts.ErrorEnvelope{
			Code:      "run_not_found",
			Message:   "Run was not found.",
			Retryable: false,
			Category:  "not_found",
		})
		return
	}
	resp, err := s.runManager.Cancel(runID)
	if err != nil {
		if errors.Is(err, runtime.ErrRunNotRunning) {
			writeEnvelopeError(w, http.StatusConflict, contracts.ErrorEnvelope{
				Code:      "run_not_running",
				Message:   "Run is not running.",
				Retryable: false,
				Category:  "conflict",
			})
			return
		}
		writeEnvelopeError(w, http.StatusNotFound, contracts.ErrorEnvelope{
			Code:      "run_not_found",
			Message:   "Run was not found.",
			Retryable: false,
			Category:  "not_found",
		})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	authCtx, ok := s.authenticateREST(w, r)
	if !ok {
		return
	}
	sid := r.PathValue("session_id")
	if !s.ownership.AuthorizeSession(authCtx, sid) {
		writeDetailError(w, http.StatusForbidden, "access denied")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"session_id": sid,
		"state":      "not_implemented",
	})
}

func (s *Server) handleCreateCheckpoint(w http.ResponseWriter, r *http.Request) {
	authCtx, ok := s.authenticateREST(w, r)
	if !ok {
		return
	}
	sid := r.PathValue("session_id")
	if !s.ownership.AuthorizeSession(authCtx, sid) {
		writeDetailError(w, http.StatusForbidden, "access denied")
		return
	}
	_ = s.metrics.RecordCheckpoint("created")
	writeJSON(w, http.StatusOK, map[string]string{
		"session_id":    sid,
		"checkpoint_id": "not_implemented",
	})
}

func (s *Server) authenticateREST(w http.ResponseWriter, r *http.Request) (contracts.AuthorizationContext, bool) {
	authCtx, err := s.identity.Verify(r)
	if err != nil {
		if errors.Is(err, runtime.ErrAuthUnconfigured) {
			writeDetailError(w, http.StatusServiceUnavailable, "service authentication is not configured")
			return contracts.AuthorizationContext{}, false
		}
		writeDetailError(w, http.StatusUnauthorized, "missing or invalid identity")
		return contracts.AuthorizationContext{}, false
	}
	return authCtx, true
}

func (s *Server) resolveAGUIPrincipal(r *http.Request) (contracts.AuthorizationContext, error) {
	authCtx, err := s.identity.Verify(r)
	if err != nil {
		if errors.Is(err, runtime.ErrAuthUnconfigured) {
			return contracts.AuthorizationContext{}, agui.ServiceUnavailableError("Service authentication is not configured.")
		}
		return contracts.AuthorizationContext{}, agui.UnauthorizedError("")
	}
	return authCtx, nil
}

func (s *Server) buildAGUITask(
	principal contracts.AuthorizationContext,
	input agui.RunAgentInput,
	messages []contracts.HarnessMessage,
	sfRuntime *contracts.SFRuntimeConfig,
	a2uiAction *contracts.SFA2UIAction,
) (contracts.HarnessTask, error) {
	if sfRuntime == nil && !s.cfg.IsReady() {
		return contracts.HarnessTask{}, agui.ServiceUnavailableError("Run configuration is unavailable.")
	}
	tenantID := principal.TenantID
	if sfRuntime != nil && strings.TrimSpace(sfRuntime.OrgID) != "" {
		tenantID = strings.TrimSpace(sfRuntime.OrgID)
	}
	workDir, err := s.workspace.RootFor(tenantID, input.ThreadID, input.RunID)
	if err != nil {
		return contracts.HarnessTask{}, agui.ValidationFailedError("Invalid workspace path segment.")
	}
	return contracts.HarnessTask{
		RunID:            input.RunID,
		SessionID:        input.ThreadID,
		TenantID:         tenantID,
		PrincipalID:      principal.PrincipalID,
		WorkingDir:       workDir,
		Messages:         messages,
		MaxTurns:         s.cfg.MaxTurns,
		Timeout:          s.cfg.DefaultTimeout(),
		StatelessHistory: sfRuntime != nil && sfRuntime.StatelessHistory,
		SFRuntime:        sfRuntime,
		A2UIAction:       a2uiAction,
		ApprovalTools:    s.cfg.ApprovalTools,
	}, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeDetailError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"detail": msg})
}

func writeEnvelopeError(w http.ResponseWriter, status int, env contracts.ErrorEnvelope) {
	writeJSON(w, status, map[string]any{"detail": env})
}
