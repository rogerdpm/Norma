package agui

import (
	"testing"
)

func TestParseSFRuntimeTreatsInvalidA2UICapabilitiesAsUnsupported(t *testing.T) {
	cfg, err := ParseSFRuntime(map[string]any{
		"sf_runtime": map[string]any{
			"session_id":       "sess_1",
			"model":            "gpt-4o-mini",
			"gateway_base_url": "http://sf-proxy:8081/v1/connectors/default",
			"session_token":    "tok",
			"a2ui": map[string]any{
				"enabled":  "yes", // wrongly typed — must not 400
				"versions": []any{"1.0"},
			},
		},
	})
	if err != nil {
		t.Fatalf("ParseSFRuntime returned error: %v", err)
	}
	if cfg == nil {
		t.Fatal("expected cfg")
	}
	if cfg.A2UI != nil {
		t.Fatalf("expected malformed a2ui to be coerced to nil, got %#v", cfg.A2UI)
	}
	if cfg.A2UIV1Enabled() {
		t.Fatal("A2UIV1Enabled should be false when capabilities are invalid")
	}
}

func TestParseSFRuntimeAcceptsValidA2UICapabilities(t *testing.T) {
	cfg, err := ParseSFRuntime(map[string]any{
		"sf_runtime": map[string]any{
			"session_id":       "sess_1",
			"model":            "gpt-4o-mini",
			"gateway_base_url": "http://sf-proxy:8081/v1/connectors/default",
			"session_token":    "tok",
			"a2ui": map[string]any{
				"enabled":  true,
				"versions": []any{"1.0"},
			},
		},
	})
	if err != nil {
		t.Fatalf("ParseSFRuntime: %v", err)
	}
	if !cfg.A2UIV1Enabled() {
		t.Fatal("expected A2UI v1 enabled")
	}
}
