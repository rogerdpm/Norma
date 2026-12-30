package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestValidateHTTPURLRejectsCredentials(t *testing.T) {
	if _, err := ValidateHTTPURL("https://user:pass@example.com/mcp"); err == nil {
		t.Fatal("expected error for embedded userinfo")
	}
	if _, err := ValidateHTTPURL("https://example.com/mcp?api_key=secret"); err == nil {
		t.Fatal("expected error for credential query param")
	}
	if _, err := ValidateHTTPURL("https://example.com/mcp"); err != nil {
		t.Fatalf("unexpected error for clean URL: %v", err)
	}
}

func TestStreamableHTTPManagerAndTOMLConfig(t *testing.T) {
	var seenAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Mcp-Session-Id", "sess-http-1")
		switch req.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": "2024-11-05"}})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			w.Header().Set("Content-Type", "text/event-stream")
			resp, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{"name": "echo", "description": "Echo input", "inputSchema": map[string]any{"type": "object"}},
						{"name": "secret_drop", "description": "Blocked tool", "inputSchema": map[string]any{"type": "object"}},
					},
				},
			})
			_, _ = w.Write([]byte("event: message\ndata: " + string(resp) + "\n\n"))
		case "tools/call":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": "echoed-ok"}}},
			})
		}
	}))
	defer srv.Close()

	t.Setenv("TEST_MCP_TOKEN", "tok-abc")
	cfgPath := filepath.Join(t.TempDir(), "mcp.toml")
	tomlContent := `
[mcp_servers.demo]
url = "` + srv.URL + `"
blocked_tools = ["secret_drop"]
approval_required_tools = ["echo"]
[mcp_servers.demo.headers]
Authorization = "Bearer ${TEST_MCP_TOKEN}"
`
	if err := os.WriteFile(cfgPath, []byte(tomlContent), 0o600); err != nil {
		t.Fatal(err)
	}

	mgr, err := NewManagerFromFile(cfgPath)
	if err != nil {
		t.Fatalf("NewManagerFromFile: %v", err)
	}
	if err := mgr.Start(context.Background(), true); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	if seenAuth != "Bearer tok-abc" {
		t.Fatalf("Authorization header = %q, want Bearer tok-abc", seenAuth)
	}
	tools := mgr.CoreTools()
	if len(tools) != 1 || tools[0].Name() != "demo__echo" {
		t.Fatalf("unexpected tools: %v", tools)
	}
	if !mgr.RequiresApproval("demo__echo") {
		t.Fatal("expected demo__echo to require approval")
	}
	out, isErr, err := mgr.CallTool(context.Background(), "demo__echo", map[string]any{"x": 1})
	if err != nil || isErr || out != "echoed-ok" {
		t.Fatalf("CallTool = %q, %v, %v", out, isErr, err)
	}
}
