package a2ui

import (
	"strconv"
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

	surfaces := col.Surfaces()
	if len(surfaces) != 1 {
		t.Fatalf("surfaces = %d, want 1", len(surfaces))
	}
	create := surfaces[0].Operations[0]["createSurface"].(map[string]any)
	comps := create["components"].([]map[string]any)
	ids := map[string]bool{}
	for _, c := range comps {
		ids[c["id"].(string)] = true
	}
	for _, want := range []string{"root", "body", "badge", "question", "choices", "divider", "other", "actions", "submit"} {
		if !ids[want] {
			t.Fatalf("question surface missing component %q", want)
		}
	}

	// Second question in the same run gets a numeric suffix.
	sid2, err := col.AddQuestion("Another?", []QuestionOption{{Label: "Yes", Value: "yes"}}, false, false, "")
	if err != nil {
		t.Fatalf("second AddQuestion: %v", err)
	}
	if sid2 != "qa_run_42_2" {
		t.Fatalf("second surfaceId = %q, want qa_run_42_2", sid2)
	}

	// Creating the same surfaceId again within the run is rejected.
	col.mu.Lock()
	col.createdSurfaceIDs["ui_run_42"] = true
	col.uiCount = 0
	col.mu.Unlock()
	if _, err := col.AddSurface(nil, []map[string]any{{"id": "root", "component": "Text", "text": "x"}}, nil); err == nil ||
		!strings.Contains(err.Error(), "was already created earlier in this run") {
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
			"dataModel": map[string]any{"qa": map[string]any{"choice": []any{"go"}}},
		},
	})
	if err != nil || act == nil {
		t.Fatalf("ParseAction = %v, %v", act, err)
	}
	msg := FormatActionMessage(act)
	if !strings.HasPrefix(msg, "[A2UI action]") || !strings.Contains(msg, "sf_qa_submit") {
		t.Fatalf("unexpected formatted message: %s", msg)
	}
	if !strings.Contains(msg, "Continue the task using this answer.") {
		t.Fatalf("missing continue instruction: %s", msg)
	}

	skip, err := ParseAction(map[string]any{
		"a2uiAction": map[string]any{
			"userAction": map[string]any{
				"name":              "sf_qa_skip",
				"surfaceId":         "qa_run_1",
				"sourceComponentId": "skip",
			},
		},
	})
	if err != nil || skip == nil {
		t.Fatalf("ParseAction skip = %v, %v", skip, err)
	}
	skipMsg := FormatActionMessage(skip)
	if !strings.Contains(skipMsg, "Proceed with sensible defaults.") {
		t.Fatalf("skip message missing defaults note: %s", skipMsg)
	}
}

func TestRejectSurfacesSFAPIWouldDrop(t *testing.T) {
	allowed := ResolveAllowedComponents(nil)

	cases := []struct {
		name string
		ops  []map[string]any
		want string
	}{
		{
			name: "Column without children",
			ops: []map[string]any{{
				"version": Version,
				"createSurface": map[string]any{
					"surfaceId": "s1",
					"components": []any{
						map[string]any{"id": "root", "component": "Column"},
					},
				},
			}},
			want: "children is required",
		},
		{
			name: "Row without children",
			ops: []map[string]any{{
				"version": Version,
				"createSurface": map[string]any{
					"surfaceId": "s1",
					"components": []any{
						map[string]any{"id": "root", "component": "Row"},
					},
				},
			}},
			want: "children is required",
		},
		{
			name: "Card without child",
			ops: []map[string]any{{
				"version": Version,
				"createSurface": map[string]any{
					"surfaceId": "s1",
					"components": []any{
						map[string]any{"id": "root", "component": "Card"},
					},
				},
			}},
			want: "Card.child is required",
		},
		{
			name: "Button without action",
			ops: []map[string]any{{
				"version": Version,
				"createSurface": map[string]any{
					"surfaceId": "s1",
					"components": []any{
						map[string]any{"id": "root", "component": "Button", "child": "t"},
						map[string]any{"id": "t", "component": "Text", "text": "Go"},
					},
				},
			}},
			want: "Button.action is required",
		},
		{
			name: "ChoicePicker without variant",
			ops: []map[string]any{{
				"version": Version,
				"createSurface": map[string]any{
					"surfaceId": "s1",
					"components": []any{
						map[string]any{
							"id": "root", "component": "ChoicePicker",
							"options": []any{map[string]any{"label": "A", "value": "a"}},
							"value":   map[string]any{"@path": "/v"},
						},
					},
				},
			}},
			want: "ChoicePicker.variant is required",
		},
		{
			name: "context array literal",
			ops: []map[string]any{{
				"version": Version,
				"createSurface": map[string]any{
					"surfaceId": "s1",
					"components": []any{
						map[string]any{"id": "root", "component": "Button", "child": "t", "action": map[string]any{
							"event": map[string]any{"name": "go", "context": map[string]any{"items": []any{"a"}}},
						}},
						map[string]any{"id": "t", "component": "Text", "text": "Go"},
					},
				},
			}},
			want: "literal scalar",
		},
		{
			name: "context object literal",
			ops: []map[string]any{{
				"version": Version,
				"createSurface": map[string]any{
					"surfaceId": "s1",
					"components": []any{
						map[string]any{"id": "root", "component": "Button", "child": "t", "action": map[string]any{
							"event": map[string]any{"name": "go", "context": map[string]any{"meta": map[string]any{"k": "v"}}},
						}},
						map[string]any{"id": "t", "component": "Text", "text": "Go"},
					},
				},
			}},
			want: "literal scalar",
		},
		{
			name: "dangling child in unreachable component",
			ops: []map[string]any{{
				"version": Version,
				"createSurface": map[string]any{
					"surfaceId": "s1",
					"components": []any{
						map[string]any{"id": "root", "component": "Text", "text": "ok"},
						map[string]any{"id": "orphan", "component": "Card", "child": "missing"},
					},
				},
			}},
			want: "unknown child",
		},
		{
			name: "updateDataModel non-object root",
			ops: []map[string]any{
				{
					"version": Version,
					"createSurface": map[string]any{
						"surfaceId":  "s1",
						"components": []any{map[string]any{"id": "root", "component": "Text", "text": "ok"}},
						"dataModel":  map[string]any{},
					},
				},
				{
					"version": Version,
					"updateDataModel": map[string]any{
						"surfaceId": "s1",
						"path":      "/",
						"value":     "not-an-object",
					},
				},
			},
			want: "root dataModel must be an object",
		},
		{
			name: "updateDataModel pointer conflict",
			ops: []map[string]any{
				{
					"version": Version,
					"createSurface": map[string]any{
						"surfaceId":  "s1",
						"components": []any{map[string]any{"id": "root", "component": "Text", "text": "ok"}},
						"dataModel":  map[string]any{"qa": "scalar"},
					},
				},
				{
					"version": Version,
					"updateDataModel": map[string]any{
						"surfaceId": "s1",
						"path":      "/qa/choice",
						"value":     []any{},
					},
				},
			},
			want: "path conflict",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := ValidateOperations(tc.ops, allowed)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestMergedComponentLimit(t *testing.T) {
	allowed := ResolveAllowedComponents(nil)
	createComps := []any{map[string]any{"id": "root", "component": "Column", "children": []any{}}}
	updateComps := make([]any, 0, 100)
	for i := 0; i < 100; i++ {
		updateComps = append(updateComps, map[string]any{
			"id": "c" + strconv.Itoa(i), "component": "Text", "text": "t",
		})
	}
	ops := []map[string]any{
		{"version": Version, "createSurface": map[string]any{"surfaceId": "s1", "components": createComps}},
		{"version": Version, "updateComponents": map[string]any{"surfaceId": "s1", "components": updateComps}},
	}
	if _, _, err := ValidateOperations(ops, allowed); err == nil || !strings.Contains(err.Error(), "too many components") {
		t.Fatalf("expected merged component limit error, got %v", err)
	}
}

func TestCreateSurfaceThenUpdateComponentsAllowed(t *testing.T) {
	allowed := ResolveAllowedComponents(nil)
	ops := []map[string]any{
		{
			"version": Version,
			"createSurface": map[string]any{
				"surfaceId": "s1",
				"catalogId": BasicCatalogID,
			},
		},
		{
			"version": Version,
			"updateComponents": map[string]any{
				"surfaceId": "s1",
				"components": []any{
					map[string]any{"id": "root", "component": "Text", "text": "hello"},
				},
			},
		},
	}
	sid, hasCreate, err := ValidateOperations(ops, allowed)
	if err != nil {
		t.Fatalf("ValidateOperations: %v", err)
	}
	if sid != "s1" || !hasCreate {
		t.Fatalf("sid=%q hasCreate=%v", sid, hasCreate)
	}
}

func TestFullOperationsRewritesSurfaceIDWithRunPrefix(t *testing.T) {
	col := NewSurfaceCollector("run-99", nil)
	ops := []map[string]any{{
		"version": Version,
		"createSurface": map[string]any{
			"surfaceId": "model_picked",
			"catalogId": BasicCatalogID,
			"components": []any{
				map[string]any{"id": "root", "component": "Text", "text": "hi"},
			},
		},
	}}
	sid, err := col.AddSurface(ops, nil, nil)
	if err != nil {
		t.Fatalf("AddSurface: %v", err)
	}
	if sid != "ui_run_99" {
		t.Fatalf("surfaceId = %q, want ui_run_99", sid)
	}
	got := col.Surfaces()[0].Operations[0]["createSurface"].(map[string]any)["surfaceId"]
	if got != "ui_run_99" {
		t.Fatalf("emitted surfaceId = %v, want ui_run_99", got)
	}
}

func TestShorthandStillGeneratesRunPrefixedID(t *testing.T) {
	col := NewSurfaceCollector("abc-1", nil)
	sid, err := col.AddSurface(nil, []map[string]any{
		{"id": "root", "component": "Text", "text": "hi"},
	}, nil)
	if err != nil {
		t.Fatalf("AddSurface: %v", err)
	}
	if sid != "ui_abc_1" {
		t.Fatalf("surfaceId = %q, want ui_abc_1", sid)
	}
}

func TestDataModelAllowsAtPrefixedCustomKeysExceptProtocol(t *testing.T) {
	allowed := ResolveAllowedComponents(nil)
	ops := []map[string]any{{
		"version": Version,
		"createSurface": map[string]any{
			"surfaceId":  "s1",
			"components": []any{map[string]any{"id": "root", "component": "Text", "text": "ok"}},
			"dataModel":  map[string]any{"@note": "fine", "qa": map[string]any{"x": 1}},
		},
	}}
	if _, _, err := ValidateOperations(ops, allowed); err != nil {
		t.Fatalf("unexpected reject for @note key: %v", err)
	}
	opsBad := []map[string]any{{
		"version": Version,
		"createSurface": map[string]any{
			"surfaceId":  "s1",
			"components": []any{map[string]any{"id": "root", "component": "Text", "text": "ok"}},
			"dataModel":  map[string]any{"@call": "nope"},
		},
	}}
	if _, _, err := ValidateOperations(opsBad, allowed); err == nil {
		t.Fatal("expected @call in data model to be rejected")
	}
}
