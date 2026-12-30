package server

import (
	"bytes"
	"context"
	"encoding/json"
	"iter"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/agui"
	"github.com/Autumn-27/norma/contracts"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/runtime"
)

// scriptedProvider drives deterministic multi-turn Norma sessions offline.
type scriptedProvider struct {
	mu    sync.Mutex
	turns []func(req llm.CompletionRequest) []llm.StreamEvent
	seen  []llm.CompletionRequest
}

func (p *scriptedProvider) Stream(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	p.mu.Lock()
	p.seen = append(p.seen, req)
	var fn func(llm.CompletionRequest) []llm.StreamEvent
	if len(p.turns) > 0 {
		fn = p.turns[0]
		p.turns = p.turns[1:]
	}
	p.mu.Unlock()
	return func(yield func(llm.StreamEvent, error) bool) {
		if fn == nil {
			yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "Done"}, nil)
			yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "end_turn"}, nil)
			yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
			return
		}
		for _, ev := range fn(req) {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func (p *scriptedProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("Done")}}, "end_turn", llm.Usage{}, nil
}

func newTestConfig(t *testing.T) runtime.Config {
	t.Helper()
	return runtime.Config{
		Provider:              "ollama",
		Model:                 "test-model",
		WorkspaceRoot:         t.TempDir(),
		WorkspaceRootExplicit: true,
		Environment:           "test",
		TestIdentityEnabled:   true,
		TimeoutMS:             30000,
		MaxTurns:              10,
	}
}

func TestHealthMatrixAndAuthIsolation(t *testing.T) {
	// 1. Unconfigured readiness -> 503, liveness -> 200.
	unreadyCfg := runtime.Config{
		Provider:      "openai",
		Model:         "unconfigured",
		WorkspaceRoot: t.TempDir(),
		Environment:   "production",
	}
	srvUnready, err := New(Options{Config: unreadyCfg, SeedFixtures: true})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	srvUnready.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health/live", nil))
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"status":"ok"}` {
		t.Fatalf("/health/live = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	srvUnready.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/health/ready unconfigured = %d, want 503", rec.Code)
	}

	// Non-test env without SF_HARNESS_SERVICE_TOKEN fails closed with 503.
	rec = httptest.NewRecorder()
	srvUnready.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/runs", bytes.NewBufferString("{}")))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("prod unconfigured auth = %d, want 503", rec.Code)
	}

	// 2. Configured test server health matrix + cross-tenant/cross-session 401/403 checks.
	cfg := newTestConfig(t)
	nh := runtime.NewNormaHarness(cfg, nil).WithProviderFactory(func(runtime.Config, contracts.HarnessTask) (llm.Provider, error) {
		return &scriptedProvider{}, nil
	})
	srv, err := New(Options{Config: cfg, Harness: nh, SeedFixtures: true})
	if err != nil {
		t.Fatal(err)
	}

	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"status":"ready"}` {
		t.Fatalf("/health/ready = %d %s", rec.Code, rec.Body.String())
	}

	// Missing Authorization -> 401.
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/v1/runs"},
		{http.MethodPost, "/v1/runs/tenant-a-run-1/cancel"},
	} {
		rec = httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString("{}")))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without auth = %d, want 401", tc.method, tc.path, rec.Code)
		}
	}

	// Cross-tenant -> 403.
	for _, tc := range []struct{ method, path, sess string }{
		{http.MethodGet, "/v1/runs/tenant-b-run-1", "tenant-b-session-1"},
		{http.MethodGet, "/v1/sessions/tenant-b-session-1", "tenant-b-session-1"},
		{http.MethodPost, "/v1/sessions/tenant-b-session-1/checkpoints", "tenant-b-session-1"},
		{http.MethodPost, "/v1/runs/tenant-b-run-1/cancel", "tenant-b-session-1"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Authorization", "Bearer test-tenant-a")
		req.Header.Set("X-Session-ID", tc.sess)
		rec = httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("cross-tenant %s %s = %d, want 403", tc.method, tc.path, rec.Code)
		}
	}

	// Same-tenant cross-session -> 403.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/runs/tenant-a-run-1"},
		{http.MethodGet, "/v1/sessions/tenant-a-session-1"},
		{http.MethodPost, "/v1/runs/tenant-a-run-1/cancel"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Authorization", "Bearer test-tenant-a")
		req.Header.Set("X-Session-ID", "tenant-a-other-session")
		rec = httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("cross-session %s %s = %d, want 403", tc.method, tc.path, rec.Code)
		}
	}
}

func TestRESTRunLifecycleAndCollisions(t *testing.T) {
	cfg := newTestConfig(t)
	nh := runtime.NewNormaHarness(cfg, nil).WithProviderFactory(func(runtime.Config, contracts.HarnessTask) (llm.Provider, error) {
		return &scriptedProvider{}, nil
	})
	srv, err := New(Options{Config: cfg, Harness: nh, SeedFixtures: true})
	if err != nil {
		t.Fatal(err)
	}

	// Blank idempotency_key -> 422.
	badReq := `{"agent_id":"norma","run_id":"r-bad","session_id":"s-bad","idempotency_key":"  ","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/runs", bytes.NewBufferString(badReq))
	req.Header.Set("Authorization", "Bearer test-tenant-a")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("blank idempotency_key = %d, want 422", rec.Code)
	}

	// Valid POST /v1/runs -> 202.
	validReq := `{"agent_id":"norma","run_id":"run-100","session_id":"sess-100","idempotency_key":"idem-100","messages":[{"role":"user","content":[{"type":"text","text":"say done"}]}]}`
	req = httptest.NewRequest(http.MethodPost, "/v1/runs", bytes.NewBufferString(validReq))
	req.Header.Set("Authorization", "Bearer test-tenant-a")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /v1/runs = %d %s", rec.Code, rec.Body.String())
	}

	// Duplicate run_id -> 409.
	req = httptest.NewRequest(http.MethodPost, "/v1/runs", bytes.NewBufferString(validReq))
	req.Header.Set("Authorization", "Bearer test-tenant-a")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate run_id = %d, want 409", rec.Code)
	}

	// Poll GET /v1/runs/run-100 until completed.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		greq := httptest.NewRequest(http.MethodGet, "/v1/runs/run-100", nil)
		greq.Header.Set("Authorization", "Bearer test-tenant-a")
		greq.Header.Set("X-Session-ID", "sess-100")
		grec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(grec, greq)
		if grec.Code != http.StatusOK {
			t.Fatalf("GET /v1/runs/run-100 = %d %s", grec.Code, grec.Body.String())
		}
		var rr contracts.RunResponse
		if err := json.Unmarshal(grec.Body.Bytes(), &rr); err != nil {
			t.Fatal(err)
		}
		if rr.Status == contracts.StatusCompleted {
			if rr.Result == nil || rr.Result.FinalOutput != "Done" || !rr.Result.Success {
				t.Fatalf("unexpected run result: %+v", rr.Result)
			}
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("timed out waiting for REST run to complete")
}

func TestAGUIEndToEndWithNormaApprovalAndA2UI(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.ServiceToken = "sf-secret-token"
	cfg.ApprovalTools = map[string]bool{"write_file": true}

	// Turn 1: model calls write_file (triggers approval interrupt).
	// Turn 2 (after resume): model emits text "All done".
	sp := &scriptedProvider{
		turns: []func(llm.CompletionRequest) []llm.StreamEvent{
			func(llm.CompletionRequest) []llm.StreamEvent {
				return []llm.StreamEvent{
					{Type: llm.SEToolUseStart, ToolID: "call-1", ToolName: "write_file"},
					{Type: llm.SEToolInputJSON, Text: `{"path":"hello.py","content":"print('ok')\n"}`},
					{Type: llm.SEMessageDelta, StopReason: "tool_use"},
					{Type: llm.SEMessageStop},
				}
			},
			func(llm.CompletionRequest) []llm.StreamEvent {
				return []llm.StreamEvent{
					{Type: llm.SETextDelta, Text: "Created hello.py"},
					{Type: llm.SEMessageDelta, StopReason: "end_turn"},
					{Type: llm.SEMessageStop},
				}
			},
		},
	}

	nh := runtime.NewNormaHarness(cfg, nil).WithProviderFactory(func(runtime.Config, contracts.HarnessTask) (llm.Provider, error) {
		return sp, nil
	})
	aguiCfg := agui.DefaultConfig()
	aguiCfg.InterruptSettle = 15 * time.Millisecond
	srv, err := New(Options{Config: cfg, Harness: nh, AGUIConfig: aguiCfg})
	if err != nil {
		t.Fatal(err)
	}

	// Start stateful AG-UI turn -> pauses for write_file approval.
	body1 := `{"threadId":"t-e2e","runId":"r-1","state":{},"messages":[{"id":"m1","role":"user","content":"create hello.py"}],"tools":[],"context":[],"forwardedProps":{}}`
	req1 := httptest.NewRequest(http.MethodPost, "/invocations", bytes.NewBufferString(body1))
	req1.Header.Set("Authorization", "Bearer sf-secret-token")
	req1.Header.Set("X-SF-Org-ID", "org-1")
	req1.Header.Set("X-SF-Workspace-ID", "ws-1")
	rec1 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("AG-UI start = %d %s", rec1.Code, rec1.Body.String())
	}

	var interruptID string
	for _, line := range strings.Split(rec1.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var frame map[string]any
		_ = json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &frame)
		if frame["type"] == "RUN_FINISHED" {
			outcome := frame["outcome"].(map[string]any)
			if outcome["type"] == "interrupt" {
				intrs := outcome["interrupts"].([]any)
				interruptID = intrs[0].(map[string]any)["id"].(string)
			}
		}
	}
	if interruptID == "" {
		t.Fatalf("did not receive interrupt in SSE stream:\n%s", rec1.Body.String())
	}

	// Resume with approval -> executes write_file and completes!
	body2 := `{"threadId":"t-e2e","runId":"r-2","state":{},"messages":[],"tools":[],"context":[],"forwardedProps":{},"resume":[{"interruptId":"` + interruptID + `","status":"resolved","payload":{"approved":true}}]}`
	req2 := httptest.NewRequest(http.MethodPost, "/api/ag-ui", bytes.NewBufferString(body2))
	req2.Header.Set("Authorization", "Bearer sf-secret-token")
	req2.Header.Set("X-SF-Org-ID", "org-1")
	req2.Header.Set("X-SF-Workspace-ID", "ws-1")
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "Created hello.py") || !strings.Contains(rec2.Body.String(), `"type":"success"`) {
		t.Fatalf("AG-UI resume failed (%d):\n%s", rec2.Code, rec2.Body.String())
	}

	// Also verify stateless SF runtime + A2UI v1.0 ask_user_question emits ACTIVITY_SNAPSHOT.
	spA2UI := &scriptedProvider{
		turns: []func(llm.CompletionRequest) []llm.StreamEvent{
			func(llm.CompletionRequest) []llm.StreamEvent {
				return []llm.StreamEvent{
					{Type: llm.SEToolUseStart, ToolID: "qa-1", ToolName: "ask_user_question"},
					{Type: llm.SEToolInputJSON, Text: `{"question":"Choose target?","options":[{"label":"Go","value":"go"}]}`},
					{Type: llm.SEMessageDelta, StopReason: "tool_use"},
					{Type: llm.SEMessageStop},
				}
			},
			func(llm.CompletionRequest) []llm.StreamEvent {
				return []llm.StreamEvent{
					{Type: llm.SETextDelta, Text: "Waiting for your choice."},
					{Type: llm.SEMessageDelta, StopReason: "end_turn"},
					{Type: llm.SEMessageStop},
				}
			},
		},
	}
	nh2 := runtime.NewNormaHarness(cfg, nil).WithProviderFactory(func(runtime.Config, contracts.HarnessTask) (llm.Provider, error) {
		return spA2UI, nil
	})
	srv2, err := New(Options{Config: cfg, Harness: nh2})
	if err != nil {
		t.Fatal(err)
	}
	a2uiBody := `{
		"threadId":"sf-sess-1","runId":"sf-run-1","state":{},"tools":[],"context":[],
		"messages":[{"id":"m1","role":"user","content":"ask me a question"}],
		"forwardedProps":{
			"sf_runtime":{
				"org_id":"org-1","workspace_id":"ws-1","session_id":"sf-sess-1",
				"model":"gpt-4o-mini","gateway_base_url":"https://gw.example/v1",
				"session_token":"sf-tok-123","stateless_history":true,
				"a2ui":{"enabled":true,"versions":["1.0"]}
			}
		}
	}`
	req3 := httptest.NewRequest(http.MethodPost, "/invocations", bytes.NewBufferString(a2uiBody))
	req3.Header.Set("Authorization", "Bearer sf-secret-token")
	rec3 := httptest.NewRecorder()
	srv2.Handler().ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK || !strings.Contains(rec3.Body.String(), `"type":"ACTIVITY_SNAPSHOT"`) || !strings.Contains(rec3.Body.String(), `"activityType":"a2ui-surface"`) {
		t.Fatalf("expected ACTIVITY_SNAPSHOT for A2UI surface, got (%d):\n%s", rec3.Code, rec3.Body.String())
	}
}

func TestTopologyHeartbeatLifecycle(t *testing.T) {
	var mu sync.Mutex
	var gotHB, gotDelete bool
	var hbBody map[string]any

	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer topo-secret" {
			http.Error(w, "unauth", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost && r.URL.Path == "/internal/v1/topology/heartbeat" {
			gotHB = true
			_ = json.NewDecoder(r.Body).Decode(&hbBody)
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/internal/v1/topology/instances/") {
			gotDelete = true
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}))
	defer cp.Close()

	hb := runtime.NewTopologyHeartbeat(runtime.TopologyOptions{
		ControlPlaneURL: cp.URL,
		Token:           "topo-secret",
		Role:            "norma",
		Version:         "1.2.3",
		Interval:        50 * time.Millisecond,
	})
	ctx := context.Background()
	hb.Start(ctx)
	time.Sleep(80 * time.Millisecond)
	hb.Stop(ctx)

	mu.Lock()
	defer mu.Unlock()
	if !gotHB || !gotDelete {
		t.Fatalf("gotHB=%v gotDelete=%v", gotHB, gotDelete)
	}
	if hbBody["component"] != "agent_harnesses" || hbBody["role"] != "norma" || hbBody["plane"] != "execution_plane" {
		t.Fatalf("unexpected heartbeat payload: %v", hbBody)
	}
}
