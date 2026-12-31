package observability

import (
	"encoding/base64"
	"errors"
	"strings"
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

func TestStreamRedactorAcrossChunkBoundaries(t *testing.T) {
	tok := "eddsa-session-secret-token-99"
	b64 := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok))

	cases := []struct {
		name      string
		chunks    []string
		forbidden []string
		wantSub   string
	}{
		{
			name:      "split_github_prefix",
			chunks:    []string{"Found ", "ghs_", "abc123456789", " in output."},
			forbidden: []string{"ghs_", "abc123456789"},
			wantSub:   "Found [REDACTED] in output.",
		},
		{
			name:      "split_session_token_byte_by_byte",
			chunks:    strings.Split("leak="+tok+" done", ""),
			forbidden: []string{tok},
			wantSub:   "leak=[REDACTED] done",
		},
		{
			name:      "split_basic_base64_token",
			chunks:    []string{"hdr: ", b64[:12], b64[12:25], b64[25:], "!"},
			forbidden: []string{b64},
			wantSub:   "hdr: [REDACTED]!",
		},
		{
			name:      "split_authorization_header",
			chunks:    []string{"Auth", "orization: Bear", "er eyJsecret", "1234567890\nok"},
			forbidden: []string{"eyJsecret", "1234567890"},
			wantSub:   "Authorization: [REDACTED]\nok",
		},
		{
			name:      "split_url_userinfo_and_utf8",
			chunks:    []string{"café ", "https://user:", "pass123", "@example.com/repo"},
			forbidden: []string{"user:pass123", "pass123"},
			wantSub:   "café https://[REDACTED]@example.com/repo",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := NewStreamRedactor(tok)
			var out strings.Builder
			for _, ch := range tc.chunks {
				out.WriteString(r.Write(ch))
			}
			out.WriteString(r.Flush())
			got := out.String()
			for _, f := range tc.forbidden {
				if strings.Contains(got, f) {
					t.Errorf("secret fragment %q leaked in %q", f, got)
				}
			}
			if got != tc.wantSub {
				t.Errorf("got %q, want %q", got, tc.wantSub)
			}
		})
	}
}
