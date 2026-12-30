package a2ui

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

func allowA2UI(context.Context, json.RawMessage, permission.Context) permission.Decision {
	return permission.Allowed()
}

// Tools returns the two side-effect-free A2UI v1.0 Norma CoreTools
// (ask_user_question and render_a2ui) wired to collector. They bypass approval gating.
func Tools(collector *SurfaceCollector) []tool.CoreTool {
	return []tool.CoreTool{
		newAskUserQuestionTool(collector),
		newRenderA2UITool(collector),
	}
}

func newAskUserQuestionTool(collector *SurfaceCollector) tool.CoreTool {
	return tool.Build(tool.Spec{
		Name:        "ask_user_question",
		Description: "Render a structured A2UI v1.0 question card for the user with optional choices and free-text input, then end your turn to await the user's response.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"question": map[string]any{"type": "string", "description": "Question prompt shown to the user."},
				"options": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"label": map[string]any{"type": "string"},
							"value": map[string]any{"type": "string"},
						},
						"required": []any{"label", "value"},
					},
				},
				"multi_select":    map[string]any{"type": "boolean"},
				"allow_free_text": map[string]any{"type": "boolean"},
				"free_text_label": map[string]any{"type": "string"},
			},
			"required": []any{"question"},
		},
		ReadOnly:    func(json.RawMessage) bool { return true },
		Concurrent:  func(json.RawMessage) bool { return false },
		Permissions: allowA2UI,
		Run: func(_ context.Context, in json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var args struct {
				Question      string           `json:"question"`
				Options       []QuestionOption `json:"options"`
				MultiSelect   bool             `json:"multi_select"`
				AllowFreeText *bool            `json:"allow_free_text"`
				FreeTextLabel string           `json:"free_text_label"`
			}
			if err := json.Unmarshal(in, &args); err != nil {
				return tool.Errorf("Error: invalid arguments: " + err.Error()), nil
			}
			allowFree := true
			if args.AllowFreeText != nil {
				allowFree = *args.AllowFreeText
			}
			sid, err := collector.AddQuestion(args.Question, args.Options, args.MultiSelect, allowFree, args.FreeTextLabel)
			if err != nil {
				return tool.Errorf(err.Error()), nil
			}
			return tool.Text(fmt.Sprintf("Rendered question surface %s. End your turn now and wait for the user's answer.", sid)), nil
		},
	})
}

func newRenderA2UITool(collector *SurfaceCollector) tool.CoreTool {
	return tool.Build(tool.Spec{
		Name:        "render_a2ui",
		Description: "Render a validated A2UI v1.0 surface using either full a2ui operations or shorthand components + data_model.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"operations": map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
				"components": map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
				"data_model": map[string]any{"type": "object"},
			},
		},
		ReadOnly:    func(json.RawMessage) bool { return true },
		Concurrent:  func(json.RawMessage) bool { return false },
		Permissions: allowA2UI,
		Run: func(_ context.Context, in json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var args struct {
				Operations []map[string]any `json:"operations"`
				Components []map[string]any `json:"components"`
				DataModel  map[string]any   `json:"data_model"`
			}
			if err := json.Unmarshal(in, &args); err != nil {
				return tool.Errorf("Error: invalid arguments: " + err.Error()), nil
			}
			sid, err := collector.AddSurface(args.Operations, args.Components, args.DataModel)
			if err != nil {
				return tool.Errorf(err.Error()), nil
			}
			return tool.Text(fmt.Sprintf("Rendered A2UI surface %s.", sid)), nil
		},
	})
}
