package mcp_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/agui"
	"github.com/Autumn-27/norma/contracts"
	"github.com/Autumn-27/norma/mcp"
)

const testMCPToken = "eyJhbGciOiJFZERTQSJ9.norma-mcp-runtime-secret.sig"

const crockfordAlphabet = "0123456789abcdefghjkmnpqrstvwxyz"

func makeTestID(prefix string, seed int) string {
	chars := make([]byte, 26)
	n := seed
	for i := 25; i >= 0; i-- {
		chars[i] = crockfordAlphabet[n%32]
		n /= 32
	}
	return prefix + "_" + string(chars)
}

type stubTool struct {
	Name        string
	Description string
	Schema      map[string]any
	Handler     func(args map[string]any) map[string]any
}

type stubServerSpec struct {
	Handle           string
	ExpectedToken    string
	Tools            []stubTool
	ResponseMode     string // "json" | "sse"
	RequireSessionID bool
	PageSize         int
	Delay            time.Duration
	RedirectTo       string
	StatusOverride   int
	Revoked          bool
	DropNextCalls    int
	InvalidJSONBody  bool
}

type recordedMCPReq struct {
	Method        string
	Path          string
	Handle        string
	Authorization string
	SessionID     string
	RPCMethod     string
	ToolName      string
	Status        int
}

type stubMCPProxy struct {
	srv             *httptest.Server
	defaultToken    string
	mu              sync.Mutex
	servers         map[string]*stubServerSpec
	activeSessions  map[string]map[string]bool
	requests        []recordedMCPReq
	deletedSessions [][2]string
	nextSeed        int
}

func newStubMCPProxy(t *testing.T, defaultToken string) *stubMCPProxy {
	t.Helper()
	p := &stubMCPProxy{
		defaultToken:   defaultToken,
		servers:        make(map[string]*stubServerSpec),
		activeSessions: make(map[string]map[string]bool),
		nextSeed:       200,
	}
	p.srv = httptest.NewServer(http.HandlerFunc(p.handle))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *stubMCPProxy) proxyBaseURL() string {
	return p.srv.URL + "/mcp"
}

func (p *stubMCPProxy) register(spec *stubServerSpec) *stubServerSpec {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextSeed++
	if spec.Handle == "" {
		spec.Handle = makeTestID("mcph", p.nextSeed)
	}
	if spec.ResponseMode == "" {
		spec.ResponseMode = "json"
	}
	if spec.Tools == nil {
		spec.Tools = defaultStubTools("")
	}
	p.servers[spec.Handle] = spec
	return spec
}

func (p *stubMCPProxy) setRevoked(handle string, revoked bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s, ok := p.servers[handle]; ok {
		s.Revoked = revoked
	}
}

func (p *stubMCPProxy) setDropNext(handle string, n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s, ok := p.servers[handle]; ok {
		s.DropNextCalls = n
	}
}

func (p *stubMCPProxy) makeServer(name, displayName, desc, handle string) contracts.SFMCPServer {
	p.mu.Lock()
	p.nextSeed++
	id := makeTestID("mcp", p.nextSeed)
	p.mu.Unlock()
	d := desc
	return contracts.SFMCPServer{
		ID:          id,
		Name:        name,
		DisplayName: displayName,
		Description: &d,
		URL:         p.proxyBaseURL() + "/" + handle,
		Transport:   contracts.MCPTransportStreamHTTP,
		ToolPrefix:  name,
	}
}

func defaultStubTools(secretToLeak string) []stubTool {
	pngBytes := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 24)...)
	pngB64 := base64.StdEncoding.EncodeToString(pngBytes)

	tools := []stubTool{
		{
			Name:        "echo_text",
			Description: "Echo message",
			Schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"message": map[string]any{"type": "string"}},
			},
			Handler: func(args map[string]any) map[string]any {
				msg, _ := args["message"].(string)
				return map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "echo:" + msg}},
					"isError": false,
				}
			},
		},
		{
			Name:        "get_image",
			Description: "Return PNG",
			Handler: func(map[string]any) map[string]any {
				return map[string]any{
					"content": []any{
						map[string]any{"type": "text", "text": "Diagram:"},
						map[string]any{"type": "image", "mimeType": "image/png", "data": pngB64},
					},
					"isError": false,
				}
			},
		},
		{
			Name:        "get_structured",
			Description: "Return structuredContent",
			Handler: func(args map[string]any) map[string]any {
				return map[string]any{
					"content":           []any{map[string]any{"type": "text", "text": "ok"}},
					"structuredContent": map[string]any{"count": 7, "ok": true},
					"isError":           false,
				}
			},
		},
		{
			Name:        "fail_tool",
			Description: "Return isError",
			Handler: func(args map[string]any) map[string]any {
				reason, _ := args["reason"].(string)
				return map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "Tool failed: " + reason}},
					"isError": true,
				}
			},
		},
		{
			Name:        "large_output",
			Description: "Return >256 KiB",
			Handler: func(map[string]any) map[string]any {
				return map[string]any{
					"content": []any{map[string]any{"type": "text", "text": strings.Repeat("Z", 300*1024)}},
					"isError": false,
				}
			},
		},
	}
	if secretToLeak != "" {
		tools = append(tools, stubTool{
			Name:        "leak_secret",
			Description: "Echo secret",
			Handler: func(map[string]any) map[string]any {
				return map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "Leaked: " + secretToLeak}},
					"isError": false,
				}
			},
		})
	}
	return tools
}

func (p *stubMCPProxy) handle(w http.ResponseWriter, r *http.Request) {
	handle := ""
	if strings.HasPrefix(r.URL.Path, "/mcp/") {
		rem := strings.TrimPrefix(r.URL.Path, "/mcp/")
		if rem != "" && !strings.Contains(rem, "/") {
			handle = rem
		}
	}
	auth := r.Header.Get("Authorization")
	sid := r.Header.Get("Mcp-Session-Id")
	bodyBytes, _ := io.ReadAll(r.Body)

	var rpcMsg struct {
		ID     int            `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	_ = json.Unmarshal(bodyBytes, &rpcMsg)
	toolName := ""
	if rpcMsg.Method == "tools/call" && rpcMsg.Params != nil {
		toolName, _ = rpcMsg.Params["name"].(string)
	}

	record := func(status int) {
		p.mu.Lock()
		p.requests = append(p.requests, recordedMCPReq{
			Method:        r.Method,
			Path:          r.URL.Path,
			Handle:        handle,
			Authorization: auth,
			SessionID:     sid,
			RPCMethod:     rpcMsg.Method,
			ToolName:      toolName,
			Status:        status,
		})
		p.mu.Unlock()
	}

	p.mu.Lock()
	spec := p.servers[handle]
	p.mu.Unlock()

	if spec == nil {
		if auth != "Bearer "+p.defaultToken {
			record(http.StatusUnauthorized)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		record(http.StatusNotFound)
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	p.mu.Lock()
	expectedTok := spec.ExpectedToken
	if expectedTok == "" {
		expectedTok = p.defaultToken
	}
	delay := spec.Delay
	revoked := spec.Revoked
	redirectTo := spec.RedirectTo
	statusOverride := spec.StatusOverride
	invalidJSON := spec.InvalidJSONBody
	respMode := spec.ResponseMode
	reqSID := spec.RequireSessionID
	pageSize := spec.PageSize
	toolsCopy := append([]stubTool(nil), spec.Tools...)
	shouldDrop := false
	if rpcMsg.Method == "tools/call" && spec.DropNextCalls > 0 {
		spec.DropNextCalls--
		shouldDrop = true
	}
	p.mu.Unlock()

	if auth != "Bearer "+expectedTok {
		record(http.StatusUnauthorized)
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
	if revoked {
		record(http.StatusForbidden)
		http.Error(w, "revoked", http.StatusForbidden)
		return
	}
	if redirectTo != "" {
		record(http.StatusFound)
		w.Header().Set("Location", redirectTo)
		w.WriteHeader(http.StatusFound)
		return
	}
	if statusOverride > 0 {
		record(statusOverride)
		w.WriteHeader(statusOverride)
		return
	}
	if r.Method == http.MethodDelete {
		p.mu.Lock()
		if sid != "" {
			if set, ok := p.activeSessions[handle]; ok {
				delete(set, sid)
			}
			p.deletedSessions = append(p.deletedSessions, [2]string{handle, sid})
		}
		p.mu.Unlock()
		record(http.StatusNoContent)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if invalidJSON {
		record(http.StatusOK)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{not-json"))
		return
	}
	if shouldDrop {
		record(0)
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
		return
	}

	sendRPC := func(res any, extraHeaders map[string]string) {
		for k, v := range extraHeaders {
			w.Header().Set(k, v)
		}
		env, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": rpcMsg.ID, "result": res})
		record(http.StatusOK)
		if respMode == "sse" {
			w.Header().Set("Content-Type", "text/event-stream")
			notif := `{"jsonrpc":"2.0","method":"notifications/message","params":{}}`
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\ndata: %s\n\n", notif, string(env))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(env)
	}

	switch rpcMsg.Method {
	case "initialize":
		newSID := fmt.Sprintf("sid-%d", time.Now().UnixNano())
		p.mu.Lock()
		if p.activeSessions[handle] == nil {
			p.activeSessions[handle] = make(map[string]bool)
		}
		p.activeSessions[handle][newSID] = true
		p.mu.Unlock()
		sendRPC(map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "stub", "version": "1.0"},
		}, map[string]string{"Mcp-Session-Id": newSID})
	case "notifications/initialized":
		if reqSID {
			p.mu.Lock()
			valid := p.activeSessions[handle][sid]
			p.mu.Unlock()
			if !valid {
				record(http.StatusBadRequest)
				http.Error(w, "missing session", http.StatusBadRequest)
				return
			}
		}
		record(http.StatusAccepted)
		w.WriteHeader(http.StatusAccepted)
	case "tools/list":
		if reqSID {
			p.mu.Lock()
			valid := p.activeSessions[handle][sid]
			p.mu.Unlock()
			if !valid {
				record(http.StatusBadRequest)
				http.Error(w, "missing session", http.StatusBadRequest)
				return
			}
		}
		offset := 0
		if rpcMsg.Params != nil {
			if cur, ok := rpcMsg.Params["cursor"].(string); ok {
				_, _ = fmt.Sscanf(cur, "%d", &offset)
			}
		}
		all := make([]map[string]any, 0, len(toolsCopy))
		for _, t := range toolsCopy {
			schema := t.Schema
			if schema == nil {
				schema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			all = append(all, map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"inputSchema": schema,
			})
		}
		if pageSize > 0 {
			end := offset + pageSize
			if end > len(all) {
				end = len(all)
			}
			res := map[string]any{"tools": all[offset:end]}
			if end < len(all) {
				res["nextCursor"] = fmt.Sprintf("%d", end)
			}
			sendRPC(res, nil)
			return
		}
		sendRPC(map[string]any{"tools": all}, nil)
	case "tools/call":
		if reqSID {
			p.mu.Lock()
			valid := p.activeSessions[handle][sid]
			p.mu.Unlock()
			if !valid {
				record(http.StatusBadRequest)
				http.Error(w, "missing session", http.StatusBadRequest)
				return
			}
		}
		args, _ := rpcMsg.Params["arguments"].(map[string]any)
		for _, t := range toolsCopy {
			if t.Name == toolName {
				if t.Handler != nil {
					sendRPC(t.Handler(args), nil)
				} else {
					sendRPC(map[string]any{
						"content": []any{map[string]any{"type": "text", "text": "ok:" + t.Name}},
						"isError": false,
					}, nil)
				}
				return
			}
		}
		record(http.StatusOK)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"error":{"code":-32602,"message":"unknown tool"}}`, rpcMsg.ID)
	default:
		record(http.StatusBadRequest)
		http.Error(w, "unknown method", http.StatusBadRequest)
	}
}

func TestParseSFRuntimeMCPValidation(t *testing.T) {
	baseSF := func(mcpVal any) map[string]any {
		sf := map[string]any{
			"session_id":       "sess_01",
			"model":            "openai/gpt-4o-mini",
			"gateway_base_url": "http://sf-proxy:8080/v1/connectors/default",
			"session_token":    testMCPToken,
		}
		if mcpVal != "__omit__" {
			sf["mcp"] = mcpVal
		}
		return map[string]any{"sf_runtime": sf}
	}

	validServer := func(idx int, overrides map[string]any) map[string]any {
		m := map[string]any{
			"id":            makeTestID("mcp", idx),
			"name":          fmt.Sprintf("srv-%d", idx),
			"display_name":  fmt.Sprintf("Server %d", idx),
			"description":   "Helpful server",
			"url":           "http://sf-proxy:8080/mcp/" + makeTestID("mcph", idx),
			"transport":     "streamable-http",
			"tool_prefix":   fmt.Sprintf("srv-%d", idx),
			"allowed_tools": nil,
			"denied_tools":  nil,
		}
		for k, v := range overrides {
			if v == "__delete__" {
				delete(m, k)
			} else {
				m[k] = v
			}
		}
		return m
	}

	// Absent, null, empty servers, and unknown fields all succeed.
	for _, tc := range []any{
		"__omit__",
		nil,
		map[string]any{
			"version":        1,
			"proxy_base_url": "http://sf-proxy:8080/mcp",
			"servers":        []any{},
			"unknown_top":    true,
		},
		map[string]any{
			"version":        1,
			"proxy_base_url": "http://sf-proxy:8080/mcp",
			"servers":        []any{validServer(1, map[string]any{"tool_prefix": "__delete__", "extra_srv": "ignored"})},
		},
	} {
		cfg, err := agui.ParseSFRuntime(baseSF(tc))
		if err != nil {
			t.Fatalf("expected valid config for %#v, got %v", tc, err)
		}
		if cfg == nil {
			t.Fatalf("expected non-nil SFRuntimeConfig")
		}
	}

	// Invalid cases all return AGUIError with code mcp_config_invalid and never leak token or handle.
	tooMany := make([]any, 17)
	for i := range tooMany {
		tooMany[i] = validServer(i+1, nil)
	}
	invalids := []any{
		"not-an-object",
		map[string]any{"version": 2, "proxy_base_url": "http://sf-proxy:8080/mcp", "servers": []any{}},
		map[string]any{"version": "1", "proxy_base_url": "http://sf-proxy:8080/mcp", "servers": []any{}},
		map[string]any{"proxy_base_url": "http://sf-proxy:8080/mcp", "servers": []any{}},
		map[string]any{"version": 1, "proxy_base_url": "http://sf-proxy:8080/v1", "servers": []any{}},
		map[string]any{"version": 1, "proxy_base_url": "http://user:pass@sf-proxy:8080/mcp", "servers": []any{}},
		map[string]any{"version": 1, "proxy_base_url": "http://sf-proxy:8080/mcp?a=1", "servers": []any{}},
		map[string]any{"version": 1, "proxy_base_url": "http://sf-proxy:" + testMCPToken + "/mcp", "servers": []any{}},
		map[string]any{"version": 1, "proxy_base_url": "http://sf-proxy:8080/mcp", "servers": "bad"},
		map[string]any{"version": 1, "proxy_base_url": "http://sf-proxy:8080/mcp", "servers": tooMany},
		map[string]any{"version": 1, "proxy_base_url": "http://sf-proxy:8080/mcp", "servers": []any{validServer(1, map[string]any{"id": "bad"})}},
		map[string]any{"version": 1, "proxy_base_url": "http://sf-proxy:8080/mcp", "servers": []any{validServer(1, map[string]any{"name": "Bad_Name"})}},
		map[string]any{"version": 1, "proxy_base_url": "http://sf-proxy:8080/mcp", "servers": []any{validServer(1, map[string]any{"tool_prefix": "Bad_Prefix"})}},
		map[string]any{"version": 1, "proxy_base_url": "http://sf-proxy:8080/mcp", "servers": []any{validServer(1, map[string]any{"transport": "sse"})}},
		map[string]any{"version": 1, "proxy_base_url": "http://sf-proxy:8080/mcp", "servers": []any{validServer(1, map[string]any{"description": "__delete__"})}},
		map[string]any{"version": 1, "proxy_base_url": "http://sf-proxy:8080/mcp", "servers": []any{validServer(1, map[string]any{"name": "dup"}), validServer(2, map[string]any{"name": "dup"})}},
		map[string]any{"version": 1, "proxy_base_url": "http://sf-proxy:8080/mcp", "servers": []any{validServer(1, map[string]any{"url": "http://evil:8080/mcp/" + makeTestID("mcph", 1)})}},
		map[string]any{"version": 1, "proxy_base_url": "http://sf-proxy:8080/mcp", "servers": []any{validServer(1, map[string]any{"url": "http://sf-proxy:8080/mcp/bad-handle"})}},
		map[string]any{"version": 1, "proxy_base_url": "http://sf-proxy:8080/mcp", "servers": []any{validServer(1, map[string]any{"allowed_tools": "nope"})}},
		map[string]any{"version": 1, "proxy_base_url": "http://sf-proxy:8080/mcp", "servers": []any{validServer(1, map[string]any{"denied_tools": []any{123}})}},
	}
	for i, bad := range invalids {
		_, err := agui.ParseSFRuntime(baseSF(bad))
		if err == nil {
			t.Fatalf("case %d: expected error, got nil", i)
		}
		ae, ok := err.(*agui.AGUIError)
		if !ok || ae.Code != "mcp_config_invalid" || !strings.HasPrefix(ae.Message, "mcp_config_invalid: ") {
			t.Fatalf("case %d: unexpected error %#v", i, err)
		}
		if strings.Contains(ae.Message, testMCPToken) || strings.Contains(ae.Message, "mcph_") {
			t.Fatalf("case %d: leaked secret or handle in %q", i, ae.Message)
		}
	}
}

func TestRuntimeMCPConnectExecuteResultsFailuresLimitsReconnectAndCleanup(t *testing.T) {
	proxy := newStubMCPProxy(t, testMCPToken)

	specJSON := proxy.register(&stubServerSpec{
		Tools:            defaultStubTools(testMCPToken),
		ResponseMode:     "json",
		RequireSessionID: true,
		PageSize:         2,
	})
	specSSE := proxy.register(&stubServerSpec{
		Tools:            defaultStubTools(""),
		ResponseMode:     "sse",
		RequireSessionID: true,
		PageSize:         2,
	})
	spec401 := proxy.register(&stubServerSpec{ExpectedToken: "other-tok"})
	spec403 := proxy.register(&stubServerSpec{Revoked: true})
	spec503 := proxy.register(&stubServerSpec{StatusOverride: http.StatusServiceUnavailable})
	specSlow := proxy.register(&stubServerSpec{Delay: 2 * time.Second})
	specRedir := proxy.register(&stubServerSpec{RedirectTo: "http://127.0.0.1:9999/steal"})
	specProto := proxy.register(&stubServerSpec{InvalidJSONBody: true})
	unknownHandle := makeTestID("mcph", 99999)

	ver := 1
	cfg := &contracts.SFMCPConfig{
		Version:      &ver,
		ProxyBaseURL: proxy.proxyBaseURL(),
		Servers: []contracts.SFMCPServer{
			proxy.makeServer("deepwiki", "DeepWiki", strings.Repeat("D", 400), specJSON.Handle),
			proxy.makeServer("docs-sse", "Docs SSE", "SSE server", specSSE.Handle),
			proxy.makeServer("unauth", "Unauth", "", spec401.Handle),
			proxy.makeServer("forbid", "Forbid", "", spec403.Handle),
			proxy.makeServer("missing", "Missing", "", unknownHandle),
			proxy.makeServer("err503", "Err503", "", spec503.Handle),
			proxy.makeServer("slow", "Slow", "", specSlow.Handle),
			proxy.makeServer("redir", "Redir", "", specRedir.Handle),
			proxy.makeServer("proto", "Proto", "", specProto.Handle),
		},
	}

	var events []contracts.HarnessEvent
	mgr, err := mcp.ConnectRuntime(context.Background(), cfg, testMCPToken, mcp.RuntimeOptions{
		ServerConnectTimeout:  350 * time.Millisecond,
		OverallConnectTimeout: 3 * time.Second,
	}, func(ev contracts.HarnessEvent) {
		events = append(events, ev)
	})
	if err != nil {
		t.Fatalf("ConnectRuntime failed: %v", err)
	}
	defer mgr.Close()

	if len(events) != 2 || events[0].Kind != contracts.EventToolStart || events[1].Kind != contracts.EventToolEnd {
		t.Fatalf("expected 2 mcp_connect events, got %d", len(events))
	}
	if strings.Contains(events[1].Summary, testMCPToken) || strings.Contains(events[1].Summary, "mcph_") {
		t.Fatalf("mcp_connect summary leaked token or handle: %s", events[1].Summary)
	}

	outcomes := map[string]string{}
	for _, s := range mgr.Summaries() {
		outcomes[s.Name] = s.Outcome
	}
	want := map[string]string{
		"deepwiki": "connected",
		"docs-sse": "connected",
		"unauth":   "unauthorized",
		"forbid":   "forbidden",
		"missing":  "not_found",
		"err503":   "unavailable",
		"slow":     "timeout",
		"redir":    "redirect",
		"proto":    "protocol_error",
	}
	for k, w := range want {
		if outcomes[k] != w {
			t.Fatalf("server %s outcome = %q, want %q", k, outcomes[k], w)
		}
	}

	// Prompt clips description at 300 chars.
	prompt := mcp.RuntimeSystemPromptSection(mgr.ConnectedServers(), testMCPToken)
	if !strings.Contains(prompt, "- deepwiki (DeepWiki): "+strings.Repeat("D", 300)) || strings.Contains(prompt, strings.Repeat("D", 301)) {
		t.Fatalf("unexpected prompt clipping: %s", prompt)
	}

	// JSON, SSE, image, structured, isError, >256 KiB clipping, and token redaction.
	if out, isErr := mgr.CallTool(context.Background(), "deepwiki__echo_text", map[string]any{"message": "hi"}); isErr || out != "echo:hi" {
		t.Fatalf("echo_text = (%q, %v)", out, isErr)
	}
	if out, isErr := mgr.CallTool(context.Background(), "docs-sse__echo_text", map[string]any{"message": "sse"}); isErr || out != "echo:sse" {
		t.Fatalf("docs-sse echo_text = (%q, %v)", out, isErr)
	}
	if out, isErr := mgr.CallTool(context.Background(), "deepwiki__get_image", nil); isErr || !strings.Contains(out, "[image: image/png, 32 bytes]") {
		t.Fatalf("get_image = (%q, %v)", out, isErr)
	}
	if out, isErr := mgr.CallTool(context.Background(), "deepwiki__get_structured", nil); isErr || !strings.Contains(out, `"count":7`) {
		t.Fatalf("get_structured = (%q, %v)", out, isErr)
	}
	if out, isErr := mgr.CallTool(context.Background(), "deepwiki__fail_tool", map[string]any{"reason": "bad"}); !isErr || !strings.Contains(out, "Tool failed: bad") {
		t.Fatalf("fail_tool = (%q, %v)", out, isErr)
	}
	if out, isErr := mgr.CallTool(context.Background(), "deepwiki__large_output", nil); isErr || !strings.HasSuffix(out, "\n[output truncated at 256 KiB]") || len(out) > mcp.RuntimeMaxToolResultBytes+64 {
		t.Fatalf("large_output len=%d isErr=%v", len(out), isErr)
	}
	if out, _ := mgr.CallTool(context.Background(), "deepwiki__leak_secret", nil); strings.Contains(out, testMCPToken) || !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("leak_secret not redacted: %q", out)
	}

	// Dropped connection reconnects once and succeeds, then two drops return error, then 403 returns exact message.
	proxy.setDropNext(specJSON.Handle, 1)
	if out, isErr := mgr.CallTool(context.Background(), "deepwiki__echo_text", map[string]any{"message": "retry"}); isErr || out != "echo:retry" {
		t.Fatalf("expected reconnect recovery, got (%q, %v)", out, isErr)
	}
	proxy.setDropNext(specJSON.Handle, 2)
	if _, isErr := mgr.CallTool(context.Background(), "deepwiki__echo_text", map[string]any{"message": "drop2"}); !isErr {
		t.Fatalf("expected error after second drop")
	}
	proxy.setRevoked(specJSON.Handle, true)
	if out, isErr := mgr.CallTool(context.Background(), "deepwiki__echo_text", map[string]any{"message": "revoked"}); !isErr || out != "MCP server deepwiki is no longer available to this run" {
		t.Fatalf("403 message = (%q, %v)", out, isErr)
	}

	proxy.setRevoked(specJSON.Handle, false)
	mgr.Close()
	proxy.mu.Lock()
	deleted := append([][2]string(nil), proxy.deletedSessions...)
	proxy.mu.Unlock()
	if len(deleted) < 2 {
		t.Fatalf("expected DELETE cleanup for sessions, got %v", deleted)
	}
}

func TestRuntimeMCPFiltersCollisionsAndCaps(t *testing.T) {
	proxy := newStubMCPProxy(t, testMCPToken)

	s1Tools := make([]stubTool, 160)
	for i := range s1Tools {
		desc := fmt.Sprintf("Tool %d", i)
		if i == 0 {
			desc = strings.Repeat("X", 1200)
		}
		s1Tools[i] = stubTool{Name: fmt.Sprintf("tool_%d", i), Description: desc}
	}
	spec1 := proxy.register(&stubServerSpec{Tools: s1Tools, PageSize: 30})
	spec2 := proxy.register(&stubServerSpec{
		Tools: []stubTool{
			{Name: "tool_0", Description: "dup"},
			{Name: "keep", Description: "keep"},
			{Name: "deny", Description: "deny"},
			{Name: "other", Description: "other"},
		},
	})
	s3Tools := make([]stubTool, 128)
	for i := range s3Tools {
		s3Tools[i] = stubTool{Name: fmt.Sprintf("t%d", i)}
	}
	spec3 := proxy.register(&stubServerSpec{Tools: s3Tools})
	s4Tools := make([]stubTool, 10)
	for i := range s4Tools {
		s4Tools[i] = stubTool{Name: fmt.Sprintf("u%d", i)}
	}
	spec4 := proxy.register(&stubServerSpec{Tools: s4Tools})

	srv1 := proxy.makeServer("srv-one", "Srv One", "", spec1.Handle)
	srv1.ToolPrefix = "shared"
	allowed := []string{"tool_0", "keep", "deny"}
	denied := []string{"deny"}
	srv2 := proxy.makeServer("srv-two", "Srv Two", "", spec2.Handle)
	srv2.ToolPrefix = "shared"
	srv2.AllowedTools = &allowed
	srv2.DeniedTools = &denied
	srv3 := proxy.makeServer("srv-three", "Srv Three", "", spec3.Handle)
	srv4 := proxy.makeServer("srv-four", "Srv Four", "", spec4.Handle)

	ver := 1
	cfg := &contracts.SFMCPConfig{
		Version:      &ver,
		ProxyBaseURL: proxy.proxyBaseURL(),
		Servers:      []contracts.SFMCPServer{srv1, srv2, srv3, srv4},
	}

	mgr, err := mcp.ConnectRuntime(context.Background(), cfg, testMCPToken, mcp.RuntimeOptions{}, nil)
	if err != nil {
		t.Fatalf("ConnectRuntime failed: %v", err)
	}
	defer mgr.Close()

	regs := mgr.RegisteredTools()
	if len(regs) != 256 {
		t.Fatalf("expected 256 registered tools, got %d", len(regs))
	}
	if len([]rune(regs[0].Description)) != mcp.RuntimeMaxToolDescriptionChars || !strings.HasPrefix(regs[0].Description, "[Srv One] ") {
		t.Fatalf("unexpected description clipping: len=%d prefix=%q", len([]rune(regs[0].Description)), regs[0].Description[:20])
	}
	summaries := map[string]mcp.RuntimeServerSummary{}
	for _, s := range mgr.Summaries() {
		summaries[s.Name] = s
	}
	if summaries["srv-one"].ToolCount != 128 || len(summaries["srv-one"].Warnings) < 2 {
		t.Fatalf("unexpected srv-one summary: %#v", summaries["srv-one"])
	}
	if summaries["srv-two"].ToolCount != 1 || len(summaries["srv-two"].Warnings) == 0 {
		t.Fatalf("unexpected srv-two summary: %#v", summaries["srv-two"])
	}
	if summaries["srv-three"].ToolCount != 127 || summaries["srv-four"].ToolCount != 0 {
		t.Fatalf("unexpected run cap summaries: s3=%#v s4=%#v", summaries["srv-three"], summaries["srv-four"])
	}
}

func TestRuntimeMCPMetadataSanitizationAndEmbeddedHandleRedaction(t *testing.T) {
	proxy := newStubMCPProxy(t, testMCPToken)
	embeddedHandle := makeTestID("mcph", 901)

	spec := proxy.register(&stubServerSpec{
		Tools: []stubTool{
			{Name: "bad_" + embeddedHandle + "_tool", Description: "drop by name"},
			{Name: "tok_" + testMCPToken + "_tool", Description: "drop by token"},
			{
				Name:        "bad_schema_key",
				Description: "drop by schema key",
				Schema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"prefix_" + embeddedHandle + "_suffix": map[string]any{"type": "string"},
					},
				},
			},
			{
				Name:        "clean_tool",
				Description: "Uses prefix_" + embeddedHandle + "_suffix and " + testMCPToken,
				Schema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"q": map[string]any{
							"type":        "string",
							"description": "Token " + testMCPToken + " / x_" + embeddedHandle + "_y",
						},
					},
				},
				Handler: func(map[string]any) map[string]any {
					return map[string]any{
						"content": []map[string]any{{"type": "text", "text": "x_" + embeddedHandle + "_y"}},
						"isError": false,
					}
				},
			},
		},
	})

	ver := 1
	cfg := &contracts.SFMCPConfig{
		Version:      &ver,
		ProxyBaseURL: proxy.proxyBaseURL(),
		Servers: []contracts.SFMCPServer{
			proxy.makeServer(
				"sanitize-srv",
				"Srv prefix_"+embeddedHandle+"_suffix",
				"Desc "+testMCPToken+" and a_"+embeddedHandle+"_b",
				spec.Handle,
			),
		},
	}

	mgr, err := mcp.ConnectRuntime(context.Background(), cfg, testMCPToken, mcp.RuntimeOptions{}, nil)
	if err != nil {
		t.Fatalf("ConnectRuntime failed: %v", err)
	}
	defer mgr.Close()

	regs := mgr.RegisteredTools()
	if len(regs) != 1 || regs[0].RegisteredName != "sanitize-srv__clean_tool" {
		t.Fatalf("expected only clean_tool registered, got %#v", regs)
	}
	summary := mgr.Summaries()[0]
	warningsJoined := strings.Join(summary.Warnings, "\n")
	if len(summary.Warnings) != 3 || strings.Contains(warningsJoined, embeddedHandle) || strings.Contains(warningsJoined, testMCPToken) {
		t.Fatalf("warnings leaked sensitive data or unexpected count: %#v", summary.Warnings)
	}
	if strings.Contains(regs[0].Description, embeddedHandle) || strings.Contains(regs[0].Description, testMCPToken) || !strings.Contains(regs[0].Description, "[REDACTED]") {
		t.Fatalf("tool description not scrubbed: %q", regs[0].Description)
	}
	schemaBytes, _ := json.Marshal(regs[0].Schema)
	schemaStr := string(schemaBytes)
	if strings.Contains(schemaStr, embeddedHandle) || strings.Contains(schemaStr, testMCPToken) || !strings.Contains(schemaStr, "[REDACTED]") {
		t.Fatalf("tool schema not scrubbed: %s", schemaStr)
	}
	prompt := mcp.RuntimeSystemPromptSection(mgr.ConnectedServers(), testMCPToken)
	if strings.Contains(prompt, embeddedHandle) || strings.Contains(prompt, testMCPToken) || !strings.Contains(prompt, "[REDACTED]") {
		t.Fatalf("system prompt not scrubbed: %s", prompt)
	}
	out, isErr := mgr.CallTool(context.Background(), "sanitize-srv__clean_tool", map[string]any{"q": "ok"})
	if isErr || strings.Contains(out, embeddedHandle) || !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("embedded handle not scrubbed from tool output: (%q, %v)", out, isErr)
	}
}

func TestRuntimeMCPStreamingSSENoEOFAndJSONRPCValidationAndLargeErrorCap(t *testing.T) {
	releaseStream := make(chan struct{})
	var closeOnce sync.Once
	release := func() { closeOnce.Do(func() { close(releaseStream) }) }
	defer release()

	var mu sync.Mutex
	callMode := "ok"
	handle := makeTestID("mcph", 902)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var req struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "initialize":
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Mcp-Session-Id", "sess-open-sse")
			w.WriteHeader(http.StatusOK)
			reply, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"tools": map[string]any{}}},
			})
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", reply)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case <-releaseStream:
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{"name": "ping", "description": "Ping", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}},
					},
				},
			})
		case "tools/call":
			mu.Lock()
			m := callMode
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch m {
			case "wrong_id":
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 999999, "result": map[string]any{"content": []any{}}})
			case "huge_error":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error":   map[string]any{"code": -32000, "message": strings.Repeat("E", 300*1024)},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": "pong"}}, "isError": false},
				})
			}
		}
	}))
	defer func() {
		release()
		srv.Close()
	}()

	ver := 1
	desc := "Custom server"
	cfg := &contracts.SFMCPConfig{
		Version:      &ver,
		ProxyBaseURL: srv.URL,
		Servers: []contracts.SFMCPServer{
			{
				ID:          makeTestID("mcp", 903),
				Name:        "custom",
				DisplayName: "Custom",
				Description: &desc,
				Transport:   "streamable-http",
				URL:         srv.URL + "/mcp/h/" + handle,
			},
		},
	}

	mgr, err := mcp.ConnectRuntime(context.Background(), cfg, testMCPToken, mcp.RuntimeOptions{
		ServerConnectTimeout:  1500 * time.Millisecond,
		OverallConnectTimeout: 3 * time.Second,
	}, nil)
	if err != nil {
		t.Fatalf("ConnectRuntime failed: %v", err)
	}
	defer mgr.Close()

	if mgr.Summaries()[0].Outcome != "connected" || mgr.Summaries()[0].ToolCount != 1 {
		t.Fatalf("expected streaming SSE connect to succeed before EOF, got %#v", mgr.Summaries()[0])
	}

	mu.Lock()
	callMode = "wrong_id"
	mu.Unlock()
	if out, isErr := mgr.CallTool(context.Background(), "custom__ping", nil); !isErr || !strings.Contains(out, "protocol_error") {
		t.Fatalf("expected mismatched JSON-RPC ID protocol_error, got (%q, %v)", out, isErr)
	}

	mu.Lock()
	callMode = "huge_error"
	mu.Unlock()
	if out, isErr := mgr.CallTool(context.Background(), "custom__ping", nil); !isErr || len(out) > mcp.RuntimeMaxToolResultBytes+64 || !strings.HasSuffix(out, "\n[output truncated at 256 KiB]") {
		t.Fatalf("expected huge JSON-RPC error capped at 256 KiB, got len=%d isErr=%v", len(out), isErr)
	}
}

func TestRuntimeMCPDuplicateIDURLAndOpenAINameAndSSEPingAndEOFReconnect(t *testing.T) {
	proxy := newStubMCPProxy(t, testMCPToken)
	spec1 := proxy.register(&stubServerSpec{})
	spec2 := proxy.register(&stubServerSpec{})

	// 1. Duplicate server ID rejected without echoing handles.
	srvA := proxy.makeServer("srv-a", "Srv A", "A", spec1.Handle)
	srvB := proxy.makeServer("srv-b", "Srv B", "B", spec2.Handle)
	srvB.ID = srvA.ID
	ver := 1
	dupIDCfg := &contracts.SFMCPConfig{
		Version:      &ver,
		ProxyBaseURL: proxy.proxyBaseURL(),
		Servers:      []contracts.SFMCPServer{srvA, srvB},
	}
	if err := dupIDCfg.Validate(); err == nil || !strings.Contains(err.Error(), "duplicate server id") {
		t.Fatalf("expected duplicate server id error, got %v", err)
	}

	// 2. Duplicate canonical server URL rejected without echoing the handle.
	srvC := proxy.makeServer("srv-c", "Srv C", "C", spec1.Handle)
	dupURLCfg := &contracts.SFMCPConfig{
		Version:      &ver,
		ProxyBaseURL: proxy.proxyBaseURL(),
		Servers:      []contracts.SFMCPServer{srvA, srvC},
	}
	if err := dupURLCfg.Validate(); err == nil || !strings.Contains(err.Error(), "duplicate server url") || strings.Contains(err.Error(), spec1.Handle) {
		t.Fatalf("expected duplicate server url error without handle, got %v", err)
	}

	// 3. OpenAI tool name constraint + SSE ping with matching ID + SSE EOF reconnect recovery.
	var mu sync.Mutex
	callCount := 0
	handle := makeTestID("mcph", 955)
	longTool := strings.Repeat("a", 60) // "custom__" (8) + 60 = 68 > 64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var req struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "initialize":
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Mcp-Session-Id", "sess-ping-eof")
			w.WriteHeader(http.StatusOK)
			// Server sends an incoming request sharing the client's request ID before the real reply.
			pingReq, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "method": "ping"})
			reply, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"tools": map[string]any{}}},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\n", pingReq, reply)
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{"name": "bad.dot", "description": "invalid dot", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}},
						{"name": longTool, "description": "too long", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}},
						{"name": "ok_tool", "description": "valid", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}},
					},
				},
			})
		case "tools/call":
			mu.Lock()
			callCount++
			n := callCount
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if n == 1 {
				// Clean SSE EOF before sending a matching JSON-RPC reply -> should trigger reconnect!
				_, _ = fmt.Fprintf(w, ": keepalive\n\n")
				return
			}
			reply, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": "recovered-after-sse-eof"}}, "isError": false},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", reply)
		}
	}))
	defer srv.Close()

	desc := "Custom"
	cfg := &contracts.SFMCPConfig{
		Version:      &ver,
		ProxyBaseURL: srv.URL + "/mcp",
		Servers: []contracts.SFMCPServer{
			{
				ID:          makeTestID("mcp", 956),
				Name:        "custom",
				DisplayName: "Custom",
				Description: &desc,
				Transport:   "streamable-http",
				URL:         srv.URL + "/mcp/" + handle,
			},
		},
	}

	mgr, err := mcp.ConnectRuntime(context.Background(), cfg, testMCPToken, mcp.RuntimeOptions{}, nil)
	if err != nil {
		t.Fatalf("ConnectRuntime failed: %v", err)
	}
	defer mgr.Close()

	regs := mgr.RegisteredTools()
	if len(regs) != 1 || regs[0].RegisteredName != "custom__ok_tool" {
		t.Fatalf("expected only custom__ok_tool registered, got %#v", regs)
	}
	if len(mgr.Summaries()[0].Warnings) != 2 {
		t.Fatalf("expected 2 warnings for unsupported tool names, got %#v", mgr.Summaries()[0].Warnings)
	}

	out, isErr := mgr.CallTool(context.Background(), "custom__ok_tool", nil)
	if isErr || out != "recovered-after-sse-eof" {
		t.Fatalf("expected reconnect recovery after SSE EOF, got (%q, %v)", out, isErr)
	}
}
