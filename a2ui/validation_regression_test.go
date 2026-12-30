package a2ui

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/contracts"
)

func createOps(comps []any) []map[string]any {
	return []map[string]any{{"version": Version, "createSurface": map[string]any{"surfaceId": "s1", "components": comps}}}
}

func TestSharedSubgraphsValidateQuickly(t *testing.T) {
	level := func(d int) []any {
		ids := make([]any, 9)
		for i := range ids {
			ids[i] = fmt.Sprintf("l%d_n%d", d, i)
		}
		return ids
	}
	comps := []any{map[string]any{"id": "root", "component": "Column", "children": level(1)}}
	for d := 1; d <= MaxTreeDepth; d++ {
		children := []any{}
		if d < MaxTreeDepth {
			children = level(d + 1)
		}
		for _, id := range level(d) {
			comps = append(comps, map[string]any{"id": id, "component": "Column", "children": children})
		}
	}

	done := make(chan error, 1)
	go func() {
		_, _, err := ValidateOperations(createOps(comps), ResolveAllowedComponents(nil))
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ValidateOperations: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("shared subgraph validation did not finish")
	}
}

func TestSharedSubgraphDeeperPathStillChecked(t *testing.T) {
	// "shared" is reached first at depth 1, then again at depth MaxTreeDepth.
	comps := []any{
		map[string]any{"id": "root", "component": "Column", "children": []any{"shared", "c1"}},
		map[string]any{"id": "shared", "component": "Card", "child": "leaf"},
		map[string]any{"id": "leaf", "component": "Text", "text": "x"},
	}
	for i := 1; i < MaxTreeDepth; i++ {
		next := fmt.Sprintf("c%d", i+1)
		if i == MaxTreeDepth-1 {
			next = "shared"
		}
		comps = append(comps, map[string]any{"id": fmt.Sprintf("c%d", i), "component": "Card", "child": next})
	}
	if _, _, err := ValidateOperations(createOps(comps), ResolveAllowedComponents(nil)); err == nil || !strings.Contains(err.Error(), "max depth") {
		t.Fatalf("expected max depth error, got %v", err)
	}
}

func TestUpdateDataModelDoesNotMutateOperations(t *testing.T) {
	ops := createOps([]any{map[string]any{"id": "root", "component": "Text", "text": "ok"}})
	update := func(path string, v any) map[string]any {
		return map[string]any{"version": Version, "updateDataModel": map[string]any{"surfaceId": "s1", "path": path, "value": v}}
	}
	ops = append(ops,
		update("/a", map[string]any{"b": map[string]any{}}),
		update("/a/b/c", "x"),
		update("/a/b", "s"),
	)
	before, _ := json.Marshal(ops)
	for range 2 {
		if _, _, err := ValidateOperations(ops, ResolveAllowedComponents(nil)); err != nil {
			t.Fatalf("ValidateOperations: %v", err)
		}
	}
	after, _ := json.Marshal(ops)
	if string(before) != string(after) {
		t.Fatalf("operations mutated:\nbefore %s\nafter  %s", before, after)
	}
}

func TestFormatActionMessageKeepsSourceAndUserMessage(t *testing.T) {
	msg := FormatActionMessage(&contracts.SFA2UIAction{UserAction: contracts.SFA2UIUserAction{
		Name: "confirm", SurfaceID: "ui_run_1", SourceComponentID: "pg_button", UserMessage: "Use PostgreSQL",
	}})
	for _, want := range []string{"pg_button", "Use PostgreSQL", "Continue the task using this answer."} {
		if !strings.Contains(msg, want) {
			t.Fatalf("message missing %q: %s", want, msg)
		}
	}
}
