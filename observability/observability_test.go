package observability

import (
	"errors"
	"testing"
	"time"
)

func TestRedactKeysAndValues(t *testing.T) {
	in := map[string]any{
		"Authorization":      "Bearer sk-secret-123",
		"apiKey":             "super-secret",
		"client_secret":      "shh",
		"x-agent-token":      "tok-1",
		"normal_field":       "hello world",
		"aws_leak":           "key is AKIAIOSFODNN7EXAMPLE here",
		"inline_secret":      "foo password=hunter2 bar",
		"bearer_val":         "  Bearer abc.def.ghi",
		"nested":             map[string]any{"refreshToken": "r1", "safe": "ok"},
		"list_with_aws_keys": []any{"ok", "ASIA1234567890ABCDEF"},
	}
	got := Redact(in).(map[string]any)
	for _, k := range []string{"Authorization", "apiKey", "client_secret", "x-agent-token", "aws_leak", "inline_secret", "bearer_val"} {
		if got[k] != "[REDACTED]" {
			t.Errorf("key %s = %v, want [REDACTED]", k, got[k])
		}
	}
	if got["normal_field"] != "hello world" {
		t.Errorf("normal_field mutated: %v", got["normal_field"])
	}
	nested := got["nested"].(map[string]any)
	if nested["refreshToken"] != "[REDACTED]" || nested["safe"] != "ok" {
		t.Errorf("nested = %v", nested)
	}
	list := got["list_with_aws_keys"].([]any)
	if list[0] != "ok" || list[1] != "[REDACTED]" {
		t.Errorf("list = %v", list)
	}
}

func TestNormalizedTraceFieldsAllowlist(t *testing.T) {
	got := NormalizedTraceFields(map[string]any{
		"tenant_id":    "t1",
		"session_id":   "s1",
		"run_id":       "r1",
		"adapter":      "norma",
		"model":        "gpt-4o",
		"tool":         "read_file",
		"policy":       "allow",
		"latency_ms":   12.5,
		"prompt":       "secret user prompt",
		"api_token":    "sk-123",
		"tool_payload": map[string]any{"x": 1},
	})
	if len(got) != 8 {
		t.Fatalf("got %d fields (%v), want 8", len(got), got)
	}
	for _, forbidden := range []string{"prompt", "api_token", "tool_payload"} {
		if _, ok := got[forbidden]; ok {
			t.Errorf("forbidden field %q leaked into trace fields", forbidden)
		}
	}
}

func TestOperationAndLLMSpansAndMetrics(t *testing.T) {
	if _, err := StartOperationSpan("mcp.call", map[string]any{"prompt": "nope"}); err == nil {
		t.Fatal("expected error for disallowed attribute")
	}
	sp, err := StartOperationSpan("mcp.call_tool", map[string]any{"mcp.server": "fs", "mcp.tool": "read"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sp.End(errors.New("sensitive error details"))
	if !sp.IsError || sp.Attributes["is_error"] != true {
		t.Errorf("expected is_error=true, got %v", sp.Attributes)
	}

	lsp := StartLLMSpan("llm.gateway.stream", "gw", "openai", "fast", "gpt-4o-mini")
	lsp.RecordLLMUsage(10, 20, 30, 42.1)
	if err := lsp.RecordLLMStatus("ok"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := lsp.RecordLLMStatus("bogus"); err == nil {
		t.Fatal("expected error for invalid llm status")
	}

	m := NewMetrics()
	if err := m.RecordRun("success"); err != nil {
		t.Fatal(err)
	}
	if err := m.RecordRun("tenant-a"); err == nil {
		t.Fatal("expected invalid run status error")
	}
	m.RecordRunLatency(25 * time.Millisecond)
	if err := m.RecordToolCall("completed"); err != nil {
		t.Fatal(err)
	}
	if err := m.RecordCheckpoint("created"); err != nil {
		t.Fatal(err)
	}
	snap := m.Snapshot()
	if snap[MetricRunSuccess] != 1 || snap[MetricToolCallCount+":completed"] != 1 {
		t.Errorf("unexpected metrics snapshot: %v", snap)
	}
}
