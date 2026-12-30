package a2ui

import (
	"strings"
	"testing"
)

func TestCollectorQuestionAndDuplicateHardening(t *testing.T) {
	col := NewSurfaceCollector("run-42", nil)
	sid, err := col.AddQuestion("Pick language", []QuestionOption{{Label: "Go", Value: "go"}, {Label: "Python", Value: "py"}}, false, true, "")
	if err != nil {
		t.Fatalf("AddQuestion failed: %v", err)
	}
	if sid != "qa_run_42" {
		t.Fatalf("surfaceId = %q, want qa_run_42", sid)
	}

	// Duplicate createSurface with same ID must fail cleanly.
	dupOps := []map[string]any{
		{
			"version": Version,
			"createSurface": map[string]any{
				"surfaceId": sid,
				"catalogId": BasicCatalogID,
				"components": []any{
					map[string]any{"id": "root", "component": "Text", "text": "dup"},
				},
			},
		},
	}
	if _, err := col.AddSurface(dupOps, nil, nil); err == nil || !strings.Contains(err.Error(), "was already created earlier in this run") {
		t.Fatalf("expected duplicate surface error, got %v", err)
	}
}

func TestEmptyAllowlistDisablesRendering(t *testing.T) {
	col := NewSurfaceCollector("run-1", []string{})
	if _, err := col.AddQuestion("Hi?", nil, false, true, ""); err == nil {
		t.Fatal("expected error when negotiated allowlist is explicitly empty")
	}
}

func TestValidationRejectsCyclesForbiddenKeysAndMissingRoot(t *testing.T) {
	allowed := ResolveAllowedComponents(nil)

	// Missing root.
	ops := []map[string]any{{
		"version": Version,
		"createSurface": map[string]any{
			"surfaceId": "s1",
			"components": []any{
				map[string]any{"id": "t1", "component": "Text", "text": "hi"},
			},
		},
	}}
	if _, _, err := ValidateOperations(ops, allowed); err == nil {
		t.Fatal("expected missing root error")
	}

	// Forbidden key @call.
	ops = []map[string]any{{
		"version": Version,
		"createSurface": map[string]any{
			"surfaceId": "s1",
			"components": []any{
				map[string]any{"id": "root", "component": "Text", "text": "hi", "@call": "evil"},
			},
		},
	}}
	if _, _, err := ValidateOperations(ops, allowed); err == nil {
		t.Fatal("expected forbidden key error")
	}

	// Cycle detection.
	ops = []map[string]any{{
		"version": Version,
		"createSurface": map[string]any{
			"surfaceId": "s1",
			"components": []any{
				map[string]any{"id": "root", "component": "Card", "child": "b"},
				map[string]any{"id": "b", "component": "Card", "child": "root"},
			},
		},
	}}
	if _, _, err := ValidateOperations(ops, allowed); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("expected cycle error, got %v", err)
	}
}

func TestParseAndFormatA2UIAction(t *testing.T) {
	act, err := ParseAction(map[string]any{
		"a2uiAction": map[string]any{
			"userAction": map[string]any{
				"name":              "sf_qa_submit",
				"surfaceId":         "qa_run_1",
				"sourceComponentId": "submit",
				"userMessage":       "Answered the question",
				"context":           map[string]any{"choice": []any{"go"}},
			},
		},
	})
	if err != nil || act == nil {
		t.Fatalf("ParseAction = %v, %v", act, err)
	}
	msg := FormatActionMessage(act)
	if !strings.HasPrefix(msg, "[A2UI action]") || !strings.Contains(msg, "sf_qa_submit") {
		t.Fatalf("unexpected formatted message: %s", msg)
	}
}
