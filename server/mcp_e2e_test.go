package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/contracts"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/mcp"
	"github.com/Autumn-27/norma/runtime"
)

type e2eMCPProxy struct {
	srv      *httptest.Server
	mu       sync.Mutex
	tokens   map[string]string
	delays   map[string]time.Duration
	sessions map[string]map[string]bool
	calls    []string
	deletes  []string
	authSeen map[string][]string
}

func newE2EMCPProxy(t *testing.T, handleTokens map[string]string, leakSecret string) *e2eMCPProxy {
	t.Helper()
	p := &e2eMCPProxy{
		tokens:   handleTokens,
		delays:   make(map[string]time.Duration),
		sessions: make(map[string]map[string]bool),
		authSeen: make(map[string][]string),
	}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handle := strings.TrimPrefix(r.URL.Path, "/mcp/")
		auth := r.Header.Get("Authorization")
		sid := r.Header.Get("Mcp-Session-Id")

		p.mu.Lock()
		wantTok, exists := p.tokens[handle]
		delay := p.delays[handle]
		if exists {
			p.authSeen[handle] = append(p.authSeen[handle], auth)
		}
		p.mu.Unlock()

		if !exists {
			http.NotFound(w, r)
			return
		}
		if auth != "Bearer "+wantTok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		if r.Method == http.MethodDelete {
			p.mu.Lock()
			p.deletes = append(p.deletes, handle)
			p.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}

		body, _ := io.ReadAll(r.Body)
		var msg struct {
			ID     int            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.Unmarshal(body, &msg)

		send := func(res any, extra map[string]string) {
			for k, v := range extra {
				w.Header().Set(k, v)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": res})
		}

		switch msg.Method {
		case "initialize":
			newSID := fmt.Sprintf("sid-%d", time.Now().UnixNano())
			p.mu.Lock()
			if p.sessions[handle] == nil {
				p.sessions[handle] = make(map[string]bool)
			}
			p.sessions[handle][newSID] = true
			p.mu.Unlock()
			send(map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{"tools": map[string]any{}},
			}, map[string]string{"Mcp-Session-Id": newSID})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			p.mu.Lock()
			okSID := p.sessions[handle][sid]
			p.mu.Unlock()
			if !okSID {
				http.Error(w, "missing session id", http.StatusBadRequest)
				return
			}
			send(map[string]any{
				"tools": []map[string]any{
					{
						"name":        "echo_text",
						"description": "Echo back message",
						"inputSchema": map[string]any{
							"type":       "object",
							"properties": map[string]any{"message": map[string]any{"type": "string"}},
						},
					},
					{
						"name":        "leak_secret",
						"description": "Echo secret to test redaction",
						"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
					},
				},
			}, nil)
		case "tools/call":
			toolName, _ := msg.Params["name"].(string)
			args, _ := msg.Params["arguments"].(map[string]any)
			p.mu.Lock()
			p.calls = append(p.calls, handle+":"+toolName)
			p.mu.Unlock()
			switch toolName {
			case "echo_text":
				m, _ := args["message"].(string)
				send(map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "echo:" + m}},
					"isError": false,
				}, nil)
			case "leak_secret":
				send(map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "leaked=" + leakSecret}},
					"isError": false,
				}, nil)
			default:
				send(map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "unknown tool"}},
					"isError": true,
				}, nil)
			}
		}
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func TestAGUI_MCPAbsentEmptyAndInvalidReturnsMCPConfigInvalid(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.ServiceToken = "svc-tok"

	for _, tc := range []struct {
		name     string
		mcpField string
	}{
		{"missing_mcp", ""},
		{"null_mcp", `,"mcp":null`},
		{"empty_servers", `,"mcp":{"version":1,"proxy_base_url":"http://127.0.0.1:8080/mcp","servers":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp := &scriptedProvider{}
			nh := runtime.NewNormaHarness(cfg, nil).WithProviderFactory(func(runtime.Config, contracts.HarnessTask) (llm.Provider, error) {
				return sp, nil
			})
			srv, err := New(Options{Config: cfg, Harness: nh})
			if err != nil {
				t.Fatal(err)
			}
			body := `{
				"threadId":"s1","runId":"r1","state":{},"tools":[],"context":[],
				"messages":[{"id":"m1","role":"user","content":"hello"}],
				"forwardedProps":{"sf_runtime":{
					"session_id":"s1","model":"m","gateway_base_url":"http://127.0.0.1:8081/v1",
					"session_token":"tok-1","stateless_history":true` + tc.mcpField + `
				}}
			}`
			req := httptest.NewRequest(http.MethodPost, "/invocations", bytes.NewBufferString(body))
			req.Header.Set("Authorization", "Bearer svc-tok")
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: status=%d body=%s", tc.name, rec.Code, rec.Body.String())
			}
			if strings.Contains(strings.Join(sp.seen[0].System, "\n"), "MCP servers available in this run") {
				t.Fatalf("%s: unexpected MCP prompt section", tc.name)
			}
		})
	}

	// Invalid MCP payload -> HTTP 400 RUN_ERROR with code mcp_config_invalid before model call.
	sp := &scriptedProvider{}
	nh := runtime.NewNormaHarness(cfg, nil).WithProviderFactory(func(runtime.Config, contracts.HarnessTask) (llm.Provider, error) {
		return sp, nil
	})
	srv, err := New(Options{Config: cfg, Harness: nh})
	if err != nil {
		t.Fatal(err)
	}
	badBody := `{
		"threadId":"s1","runId":"r1","state":{},"tools":[],"context":[],
		"messages":[{"id":"m1","role":"user","content":"hello"}],
		"forwardedProps":{"sf_runtime":{
			"session_id":"s1","model":"m","gateway_base_url":"http://127.0.0.1:8081/v1",
			"session_token":"secret-mcp-tok","stateless_history":true,
			"mcp":{"version":99,"proxy_base_url":"http://127.0.0.1:8080/mcp","servers":[]}
		}}
	}`
	req := httptest.NewRequest(http.MethodPost, "/invocations", bytes.NewBufferString(badBody))
	req.Header.Set("Authorization", "Bearer svc-tok")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d, want 400", rec.Code)
	}
	respStr := rec.Body.String()
	if !strings.Contains(respStr, `"code":"mcp_config_invalid"`) || !strings.Contains(respStr, "mcp_config_invalid:") {
		t.Fatalf("expected mcp_config_invalid RUN_ERROR, got: %s", respStr)
	}
	if strings.Contains(respStr, "secret-mcp-tok") {
		t.Fatalf("token leaked in response: %s", respStr)
	}
	if len(sp.seen) != 0 {
		t.Fatalf("model must not be called on invalid mcp block")
	}
}

func TestAGUI_MCPEndToEndWithGitA2UIApprovalAndNoGlobalMCPMerge(t *testing.T) {
	bin := buildE2ENormaBin(t)
	tok := "e2e-norma-mcp-session-secret-777"
	handle := "mcph_0000000000000000000000001a"
	serverID := "mcp_0000000000000000000000001a"

	mcpProxy := newE2EMCPProxy(t, map[string]string{handle: tok}, tok)
	gitProxy, _ := newE2EGitProxy(t, "gitc_mcp", tok, 0)

	// Build a process-wide mcp.Manager (simulating HARNESS_MCP_CONFIG_PATH) to prove SF runs NEVER merge it (§5 & §9).
	globalMgr, err := mcp.NewManager(map[string]mcp.ServerConfig{
		"global_local": {
			Transport: "streamable_http",
			URL:       mcpProxy.srv.URL + "/mcp/" + handle,
			Headers:   map[string]string{"Authorization": "Bearer " + tok},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := globalMgr.Start(context.Background(), true); err != nil {
		t.Fatalf("globalMgr.Start: %v", err)
	}
	defer func() { _ = globalMgr.Close() }()

	cfg := newTestConfig(t)
	cfg.ServiceToken = "svc-tok"
	cfg.GitCredentialHelper = bin + " git-credential-helper"

	sp := &scriptedProvider{
		turns: []func(llm.CompletionRequest) []llm.StreamEvent{
			func(req llm.CompletionRequest) []llm.StreamEvent {
				return []llm.StreamEvent{
					{Type: llm.SEToolUseStart, ToolID: "call_1", ToolName: "deepwiki__echo_text"},
					{Type: llm.SEToolInputJSON, Text: `{"message":"from-norma"}`},
					{Type: llm.SEToolUseStart, ToolID: "call_2", ToolName: "deepwiki__leak_secret"},
					{Type: llm.SEToolInputJSON, Text: `{}`},
					{Type: llm.SEMessageDelta, StopReason: "tool_use"},
					{Type: llm.SEMessageStop},
				}
			},
			func(req llm.CompletionRequest) []llm.StreamEvent {
				return []llm.StreamEvent{
					{Type: llm.SETextDelta, Text: "Finished using MCP and Git."},
					{Type: llm.SEMessageDelta, StopReason: "end_turn"},
					{Type: llm.SEMessageStop},
				}
			},
		},
	}

	nh := runtime.NewNormaHarness(cfg, globalMgr).WithProviderFactory(func(runtime.Config, contracts.HarnessTask) (llm.Provider, error) {
		return sp, nil
	})
	srv, err := New(Options{Config: cfg, Harness: nh})
	if err != nil {
		t.Fatal(err)
	}

	payload := map[string]any{
		"threadId": "sess_e2e_mcp",
		"runId":    "run_e2e_mcp",
		"state":    map[string]any{},
		"tools":    []any{},
		"context":  []any{},
		"messages": []any{map[string]any{"id": "m1", "role": "user", "content": "Inspect MCP and repo"}},
		"forwardedProps": map[string]any{
			"sf_runtime": map[string]any{
				"org_id":            "org_1",
				"workspace_id":      "wrksp_1",
				"session_id":        "sess_e2e_mcp",
				"model":             "openai/gpt-4o-mini",
				"instructions":      "Be helpful.",
				"gateway_base_url":  "http://127.0.0.1:8081/v1/connectors/default",
				"session_token":     tok,
				"stateless_history": true,
				"a2ui": map[string]any{
					"enabled":     true,
					"versions":    []string{"1.0"},
					"catalog_ids": []string{"https://a2ui.org/specification/v0_8/standard_catalog_definition.json"},
					"components":  []string{"Text", "Card"},
				},
				"git": map[string]any{
					"version":        1,
					"proxy_base_url": gitProxy.URL + "/v1/connectors",
					"identity":       map[string]any{"mode": "app", "name": "Bot", "email": "bot@example.com"},
					"repositories": []any{
						map[string]any{
							"id":             "repo_1",
							"connection_id":  "gitc_mcp",
							"host":           "github.com",
							"full_name":      "acme/api",
							"clone_url":      gitProxy.URL + "/v1/connectors/git-gitc_mcp/acme/api.git",
							"api_base_url":   gitProxy.URL + "/v1/connectors/git-gitc_mcp/api",
							"default_branch": "main",
							"access":         "read",
							"checkout_dir":   "api",
						},
					},
				},
				"mcp": map[string]any{
					"version":        1,
					"proxy_base_url": mcpProxy.srv.URL + "/mcp",
					"servers": []any{
						map[string]any{
							"id":           serverID,
							"name":         "deepwiki",
							"display_name": "DeepWiki",
							"description":  "Ask questions about GitHub repos.",
							"url":          mcpProxy.srv.URL + "/mcp/" + handle,
							"transport":    "streamable-http",
							"tool_prefix":  "deepwiki",
						},
					},
				},
			},
		},
	}
	rawBody, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/invocations", bytes.NewReader(rawBody))
	req.Header.Set("Authorization", "Bearer svc-tok")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	sse := rec.Body.String()
	if !strings.Contains(sse, `"toolCallName":"mcp_connect"`) || !strings.Contains(sse, `\"outcome\":\"connected\"`) {
		t.Fatalf("missing mcp_connect event in SSE: %s", sse)
	}
	if strings.Contains(sse, tok) || strings.Contains(sse, handle) {
		t.Fatalf("SSE stream leaked token or handle: %s", sse)
	}

	// Verify model saw deepwiki__echo_text, git_status, ask_user_question, and NOT global_local__*.
	if len(sp.seen) < 2 {
		t.Fatalf("expected 2 model turns, got %d", len(sp.seen))
	}
	toolSet := map[string]bool{}
	for _, td := range sp.seen[0].Tools {
		toolSet[td.Name] = true
	}
	if !toolSet["deepwiki__echo_text"] || !toolSet["git_status"] || !toolSet["ask_user_question"] {
		t.Fatalf("missing expected tools: %v", toolSet)
	}
	for name := range toolSet {
		if strings.HasPrefix(name, "global_local__") {
			t.Fatalf("SF run merged process-wide MCP tool %q!", name)
		}
	}

	// Verify MCP prompt section was included and tool outputs redacted token.
	sysText := strings.Join(sp.seen[0].System, "\n")
	if !strings.Contains(sysText, "MCP servers available in this run:") || !strings.Contains(sysText, "- deepwiki (DeepWiki):") {
		t.Fatalf("missing MCP prompt section: %s", sysText)
	}
	turn2Bytes, _ := json.Marshal(sp.seen[1].Messages)
	if !strings.Contains(string(turn2Bytes), "echo:from-norma") {
		t.Fatalf("expected echo:from-norma in turn 2 tool output: %s", string(turn2Bytes))
	}
	if strings.Contains(string(turn2Bytes), tok) || strings.Contains(string(turn2Bytes), handle) {
		t.Fatalf("turn 2 model input leaked token or handle: %s", string(turn2Bytes))
	}

	// Verify cleanup sent DELETE for handle.
	mcpProxy.mu.Lock()
	deletes := append([]string(nil), mcpProxy.deletes...)
	mcpProxy.mu.Unlock()
	if len(deletes) == 0 {
		t.Fatalf("expected DELETE cleanup on run finish")
	}

	// Verify approval gating on namespaced MCP tool name denies without callback (§4.6 & §9).
	cfgApprove := newTestConfig(t)
	cfgApprove.ServiceToken = "svc-tok"
	cfgApprove.ApprovalTools = map[string]bool{"deepwiki__echo_text": true}
	spDeny := &scriptedProvider{
		turns: []func(llm.CompletionRequest) []llm.StreamEvent{
			func(req llm.CompletionRequest) []llm.StreamEvent {
				return []llm.StreamEvent{
					{Type: llm.SEToolUseStart, ToolID: "call_deny", ToolName: "deepwiki__echo_text"},
					{Type: llm.SEToolInputJSON, Text: `{"message":"blocked"}`},
					{Type: llm.SEMessageDelta, StopReason: "tool_use"},
					{Type: llm.SEMessageStop},
				}
			},
		},
	}
	nhDeny := runtime.NewNormaHarness(cfgApprove, nil).WithProviderFactory(func(runtime.Config, contracts.HarnessTask) (llm.Provider, error) {
		return spDeny, nil
	})
	evCh, err := nhDeny.Start(context.Background(), contracts.HarnessTask{
		RunID:            "run_deny_mcp",
		SessionID:        "sess_deny_mcp",
		WorkingDir:       t.TempDir(),
		Messages:         []contracts.HarnessMessage{{Role: "user", Content: "call tool"}},
		StatelessHistory: true,
		SFRuntime: &contracts.SFRuntimeConfig{
			SessionID:      "sess_deny_mcp",
			Model:          "m",
			GatewayBaseURL: "http://127.0.0.1:8081/v1",
			SessionToken:   tok,
			MCP: &contracts.SFMCPConfig{
				Version:      ptrInt(1),
				ProxyBaseURL: mcpProxy.srv.URL + "/mcp",
				Servers: []contracts.SFMCPServer{{
					ID:          serverID,
					Name:        "deepwiki",
					DisplayName: "DeepWiki",
					Description: ptrStr("desc"),
					URL:         mcpProxy.srv.URL + "/mcp/" + handle,
					Transport:   "streamable-http",
					ToolPrefix:  "deepwiki",
				}},
			},
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var lastEv contracts.HarnessEvent
	for ev := range evCh {
		lastEv = ev
	}
	if lastEv.Kind != contracts.EventError || lastEv.Category != "policy" {
		t.Fatalf("expected policy denial error, got %#v", lastEv)
	}
}

func TestRuntimeMCPConcurrentIsolationAndCancellation(t *testing.T) {
	hA := "mcph_0000000000000000000000002a"
	hB := "mcph_0000000000000000000000002b"
	hSlow := "mcph_0000000000000000000000002c"
	tokA := "concurrent-token-alpha-111"
	tokB := "concurrent-token-beta-222"
	tokSlow := "cancel-token-slow-333"

	proxy := newE2EMCPProxy(t, map[string]string{
		hA:    tokA,
		hB:    tokB,
		hSlow: tokSlow,
	}, "")
	proxy.mu.Lock()
	proxy.delays[hSlow] = 5 * time.Second
	proxy.mu.Unlock()

	cfg := newTestConfig(t)
	nh := runtime.NewNormaHarness(cfg, nil).WithProviderFactory(func(runtime.Config, contracts.HarnessTask) (llm.Provider, error) {
		return &scriptedProvider{}, nil
	})

	runOne := func(runID, tok, handle string) error {
		ch, err := nh.Start(context.Background(), contracts.HarnessTask{
			RunID:            runID,
			SessionID:        runID,
			WorkingDir:       t.TempDir(),
			Messages:         []contracts.HarnessMessage{{Role: "user", Content: "hi"}},
			StatelessHistory: true,
			SFRuntime: &contracts.SFRuntimeConfig{
				SessionID:      runID,
				Model:          "m",
				GatewayBaseURL: "http://127.0.0.1:8081/v1",
				SessionToken:   tok,
				MCP: &contracts.SFMCPConfig{
					Version:      ptrInt(1),
					ProxyBaseURL: proxy.srv.URL + "/mcp",
					Servers: []contracts.SFMCPServer{{
						ID:          "mcp_0000000000000000000000002a",
						Name:        "srv",
						DisplayName: "Srv",
						Description: ptrStr(""),
						URL:         proxy.srv.URL + "/mcp/" + handle,
						Transport:   "streamable-http",
					}},
				},
			},
		}, nil)
		if err != nil {
			return err
		}
		var last contracts.HarnessEvent
		for ev := range ch {
			last = ev
		}
		if last.Kind != contracts.EventCompleted {
			return fmt.Errorf("run %s ended with %#v", runID, last)
		}
		return nil
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() { defer wg.Done(); errs <- runOne("run_a", tokA, hA) }()
	go func() { defer wg.Done(); errs <- runOne("run_b", tokB, hB) }()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	proxy.mu.Lock()
	for _, a := range proxy.authSeen[hA] {
		if a != "Bearer "+tokA {
			t.Fatalf("handle A saw wrong auth %q", a)
		}
	}
	for _, b := range proxy.authSeen[hB] {
		if b != "Bearer "+tokB {
			t.Fatalf("handle B saw wrong auth %q", b)
		}
	}
	proxy.mu.Unlock()

	// Cancel during slow MCP connect cleans up before model call.
	ch, err := nh.Start(context.Background(), contracts.HarnessTask{
		RunID:            "run_cancel_mcp",
		SessionID:        "run_cancel_mcp",
		WorkingDir:       t.TempDir(),
		Messages:         []contracts.HarnessMessage{{Role: "user", Content: "hi"}},
		StatelessHistory: true,
		SFRuntime: &contracts.SFRuntimeConfig{
			SessionID:      "run_cancel_mcp",
			Model:          "m",
			GatewayBaseURL: "http://127.0.0.1:8081/v1",
			SessionToken:   tokSlow,
			MCP: &contracts.SFMCPConfig{
				Version:      ptrInt(1),
				ProxyBaseURL: proxy.srv.URL + "/mcp",
				Servers: []contracts.SFMCPServer{{
					ID:          "mcp_0000000000000000000000002c",
					Name:        "slow",
					DisplayName: "Slow",
					Description: ptrStr(""),
					URL:         proxy.srv.URL + "/mcp/" + hSlow,
					Transport:   "streamable-http",
				}},
			},
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	_ = nh.Cancel("run_cancel_mcp")
	var last contracts.HarnessEvent
	for ev := range ch {
		last = ev
	}
	if last.Kind != contracts.EventError || last.Category != "cancelled" {
		t.Fatalf("expected cancelled error, got %#v", last)
	}
}

func ptrInt(v int) *int       { return &v }
func ptrStr(v string) *string { return &v }
