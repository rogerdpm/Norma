// Package a2ui implements A2UI v1.0 validation, surface collection, duplicate
// surface hardening, action intake, and Norma CoreTools (ask_user_question and
// render_a2ui) matching agent_harnesses' A2UI v1.0 over AG-UI specification.
package a2ui

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"sync"

	"github.com/Autumn-27/norma/contracts"
)

// A2UI v1.0 protocol constants and limits.
const (
	Version                 = "1.0"
	ActivityType            = "a2ui-surface"
	BasicCatalogID          = "https://a2ui.org/specification/v1_0/catalogs/basic/catalog.json"
	MaxSnapshotBytes        = 65_536
	MaxComponentsPerSurface = 100
	MaxSurfacesPerRun       = 3
	MaxTreeDepth            = 10
	MaxChoiceOptions        = 20
	MaxTextLength           = 4_000
	MaxQuestionLength       = 1_000
	MaxOptionLabelLength    = 200
	MaxRenderA2UIRetries    = 2
	MaxJSONPointerLength    = 256
)

// SystemPromptAddition is appended to system instructions when A2UI v1.0 is negotiated.
const SystemPromptAddition = `You have A2UI v1.0 rendering tools available (ask_user_question and render_a2ui).
Use ask_user_question when you need structured clarification or a choice from the user — call it once and end your turn cleanly without repeating the full form in prose.
Use render_a2ui to present rich structured cards or interactive forms using only the negotiated basic catalog components. Always include a "root" component and unique surfaceId values.`

var (
	surfaceIDRe   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,80}$`)
	componentIDRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	actionNameRe  = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	optionValueRe = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)
	nonAlnumRe    = regexp.MustCompile(`[^a-z0-9]+`)
)

// ToolNames lists the side-effect-free A2UI emitter tool names that bypass approval gating.
var ToolNames = map[string]bool{
	"ask_user_question": true,
	"render_a2ui":       true,
}

// AllowedComponents is the canonical 9-component basic catalog allowlist.
var AllowedComponents = map[string]bool{
	"Column":       true,
	"Row":          true,
	"Card":         true,
	"Text":         true,
	"Divider":      true,
	"Button":       true,
	"TextField":    true,
	"CheckBox":     true,
	"ChoicePicker": true,
}

var componentAllowedProps = map[string]map[string]bool{
	"Column":       {"children": true, "justify": true, "align": true},
	"Row":          {"children": true, "justify": true, "align": true},
	"Card":         {"child": true},
	"Text":         {"text": true, "variant": true},
	"Divider":      {"axis": true},
	"Button":       {"child": true, "variant": true, "action": true},
	"TextField":    {"value": true, "label": true, "placeholder": true, "variant": true},
	"CheckBox":     {"value": true, "label": true},
	"ChoicePicker": {"value": true, "options": true, "label": true, "variant": true, "displayStyle": true, "filterable": true},
}

var forbiddenGlobalKeys = map[string]bool{
	"@catalogId":   true,
	"@metadata":    true,
	"@checks":      true,
	"@call":        true,
	"functionCall": true,
	"obscured":     true,
}

// ResolveAllowedComponents intersects negotiated components with the 9-component basic catalog.
// A nil negotiated slice defaults to all 9 components; an explicit non-nil empty slice disables rendering.
func ResolveAllowedComponents(negotiated []string) map[string]bool {
	if negotiated == nil {
		out := make(map[string]bool, len(AllowedComponents))
		maps.Copy(out, AllowedComponents)
		return out
	}
	out := make(map[string]bool, len(negotiated))
	for _, c := range negotiated {
		if AllowedComponents[c] {
			out[c] = true
		}
	}
	return out
}

// ValidateOperations validates a snapshot's a2ui_operations array and returns the
// target surfaceId and whether createSurface is present.
func ValidateOperations(ops []map[string]any, allowed map[string]bool) (surfaceID string, hasCreate bool, err error) {
	if len(ops) == 0 {
		return "", false, errors.New("a2ui_operations must not be empty")
	}
	if len(allowed) == 0 {
		return "", false, errors.New("A2UI component allowlist is empty; rendering is disabled")
	}

	raw, err := json.Marshal(map[string]any{"a2ui_operations": ops})
	if err != nil {
		return "", false, fmt.Errorf("failed to serialize operations: %w", err)
	}
	if len(raw) > MaxSnapshotBytes {
		return "", false, fmt.Errorf("snapshot exceeds %d bytes (%d)", MaxSnapshotBytes, len(raw))
	}

	for idx, op := range ops {
		if v, _ := op["version"].(string); v != Version {
			return "", false, fmt.Errorf("operation[%d]: version must be %q", idx, Version)
		}
		var opKey string
		for k := range op {
			if k == "version" {
				continue
			}
			if opKey != "" {
				return "", false, fmt.Errorf("operation[%d]: must contain exactly one operation key", idx)
			}
			opKey = k
		}
		body, ok := op[opKey].(map[string]any)
		if !ok || body == nil {
			return "", false, fmt.Errorf("operation[%d]: %q must be an object", idx, opKey)
		}

		sid, _ := body["surfaceId"].(string)
		if !surfaceIDRe.MatchString(sid) {
			return "", false, fmt.Errorf("operation[%d]: invalid surfaceId %q", idx, sid)
		}
		if surfaceID == "" {
			surfaceID = sid
		} else if surfaceID != sid {
			return "", false, fmt.Errorf("operation[%d]: all operations must target one surfaceId (%q != %q)", idx, sid, surfaceID)
		}

		switch opKey {
		case "deleteSurface":
			if len(ops) != 1 {
				return "", false, errors.New("deleteSurface must be the only operation in a snapshot")
			}
			for k := range body {
				if k != "surfaceId" {
					return "", false, fmt.Errorf("deleteSurface: unexpected key %q", k)
				}
			}
		case "createSurface":
			if idx != 0 {
				return "", false, errors.New("createSurface must be at index 0")
			}
			hasCreate = true
			if err := validateCreateSurface(body, allowed); err != nil {
				return "", false, fmt.Errorf("createSurface: %w", err)
			}
		case "updateComponents":
			if idx == 0 {
				return "", false, errors.New("non-delete snapshot must begin with createSurface")
			}
			if err := validateUpdateComponents(body, allowed); err != nil {
				return "", false, fmt.Errorf("updateComponents: %w", err)
			}
		case "updateDataModel":
			if idx == 0 {
				return "", false, errors.New("non-delete snapshot must begin with createSurface")
			}
			if err := validateUpdateDataModel(body); err != nil {
				return "", false, fmt.Errorf("updateDataModel: %w", err)
			}
		default:
			return "", false, fmt.Errorf("operation[%d]: unsupported operation %q", idx, opKey)
		}
	}
	return surfaceID, hasCreate, nil
}

func validateCreateSurface(body map[string]any, allowed map[string]bool) error {
	for k := range body {
		switch k {
		case "surfaceId", "catalogId", "components", "dataModel", "sendDataModel":
		default:
			return fmt.Errorf("unexpected key %q", k)
		}
	}
	if sdm, exists := body["sendDataModel"]; exists {
		b, ok := sdm.(bool)
		if !ok || b {
			return errors.New("sendDataModel must be false or omitted")
		}
	}
	if cid, exists := body["catalogId"]; exists {
		s, ok := cid.(string)
		if !ok || s != BasicCatalogID {
			return fmt.Errorf("catalogId must be %q", BasicCatalogID)
		}
	}
	if dm, exists := body["dataModel"]; exists && dm != nil {
		m, ok := dm.(map[string]any)
		if !ok {
			return errors.New("dataModel must be an object")
		}
		if err := validateLiteral(m, 0); err != nil {
			return fmt.Errorf("dataModel: %w", err)
		}
	}
	rawComps, ok := body["components"]
	if !ok {
		return errors.New("components is required")
	}
	comps, err := asObjectSlice(rawComps)
	if err != nil {
		return fmt.Errorf("components: %w", err)
	}
	return validateComponentsAndTree(comps, allowed)
}

func validateUpdateComponents(body map[string]any, allowed map[string]bool) error {
	for k := range body {
		if k != "surfaceId" && k != "components" {
			return fmt.Errorf("unexpected key %q", k)
		}
	}
	comps, err := asObjectSlice(body["components"])
	if err != nil {
		return fmt.Errorf("components: %w", err)
	}
	return validateComponentsAndTree(comps, allowed)
}

func validateUpdateDataModel(body map[string]any) error {
	for k := range body {
		if k != "surfaceId" && k != "path" && k != "value" {
			return fmt.Errorf("unexpected key %q", k)
		}
	}
	if p, exists := body["path"]; exists && p != nil {
		s, ok := p.(string)
		if !ok || !isValidPointer(s) {
			return errors.New("path must be a JSON pointer starting with '/'")
		}
	}
	if v, exists := body["value"]; exists {
		if err := validateLiteral(v, 0); err != nil {
			return fmt.Errorf("value: %w", err)
		}
	}
	return nil
}

func validateComponentsAndTree(comps []map[string]any, allowed map[string]bool) error {
	if len(comps) == 0 {
		return errors.New("components must not be empty")
	}
	if len(comps) > MaxComponentsPerSurface {
		return fmt.Errorf("too many components (%d > %d)", len(comps), MaxComponentsPerSurface)
	}
	byID := make(map[string]map[string]any, len(comps))
	for i, c := range comps {
		id, _ := c["id"].(string)
		if !componentIDRe.MatchString(id) {
			return fmt.Errorf("components[%d]: invalid id %q", i, id)
		}
		if _, dup := byID[id]; dup {
			return fmt.Errorf("duplicate component id %q", id)
		}
		kind, _ := c["component"].(string)
		if !allowed[kind] {
			return fmt.Errorf("component %q (%q) is not allowed", id, kind)
		}
		if err := validateComponentProps(id, kind, c); err != nil {
			return err
		}
		byID[id] = c
	}
	if _, hasRoot := byID["root"]; !hasRoot {
		return errors.New("components must include a \"root\" component")
	}
	visiting := map[string]bool{}
	visited := map[string]bool{}
	var checkTree func(id string, depth int) error
	checkTree = func(id string, depth int) error {
		if depth > MaxTreeDepth {
			return fmt.Errorf("component tree exceeds max depth %d at %q", MaxTreeDepth, id)
		}
		if visiting[id] {
			return fmt.Errorf("cycle detected at component %q", id)
		}
		if visited[id] {
			return nil
		}
		visiting[id] = true
		comp := byID[id]
		var children []string
		if ch, ok := comp["child"].(string); ok && ch != "" {
			children = append(children, ch)
		}
		if rawList, exists := comp["children"]; exists {
			if list, err := asStringSlice(rawList); err == nil {
				children = append(children, list...)
			}
		}
		for _, cid := range children {
			if _, exists := byID[cid]; !exists {
				return fmt.Errorf("component %q references unknown child %q", id, cid)
			}
			if err := checkTree(cid, depth+1); err != nil {
				return err
			}
		}
		visiting[id] = false
		visited[id] = true
		return nil
	}
	return checkTree("root", 1)
}

func validateComponentProps(id, kind string, c map[string]any) error {
	allowedProps := componentAllowedProps[kind]
	for k, v := range c {
		if forbiddenGlobalKeys[k] {
			return fmt.Errorf("component %q: forbidden key %q", id, k)
		}
		if k == "id" || k == "component" {
			continue
		}
		if k == "@accessibility" {
			m, ok := v.(map[string]any)
			if !ok {
				return fmt.Errorf("component %q: @accessibility must be an object", id)
			}
			if err := validateLiteral(m, 0); err != nil {
				return fmt.Errorf("component %q: @accessibility: %w", id, err)
			}
			continue
		}
		if !allowedProps[k] {
			return fmt.Errorf("component %q (%s): disallowed property %q", id, kind, k)
		}
	}

	switch kind {
	case "Column", "Row":
		if ch, exists := c["children"]; exists {
			if _, err := asStringSlice(ch); err != nil {
				return fmt.Errorf("component %q: children must be a string list", id)
			}
		}
		for _, k := range []string{"justify", "align"} {
			if v, exists := c[k]; exists {
				if _, ok := v.(string); !ok {
					return fmt.Errorf("component %q: %s must be a string", id, k)
				}
			}
		}
	case "Card":
		if ch, exists := c["child"]; exists {
			s, ok := ch.(string)
			if !ok || strings.TrimSpace(s) == "" {
				return fmt.Errorf("component %q: child must be a non-empty string", id)
			}
		}
	case "Text":
		if err := validateStringOrPath(c["text"], true); err != nil {
			return fmt.Errorf("component %q: text: %w", id, err)
		}
		if v, exists := c["variant"]; exists {
			s, _ := v.(string)
			if s != "body" && s != "caption" {
				return fmt.Errorf("component %q: invalid Text variant %q", id, s)
			}
		}
	case "Divider":
		if v, exists := c["axis"]; exists {
			s, _ := v.(string)
			if s != "horizontal" && s != "vertical" {
				return fmt.Errorf("component %q: invalid Divider axis %q", id, s)
			}
		}
	case "Button":
		ch, ok := c["child"].(string)
		if !ok || strings.TrimSpace(ch) == "" {
			return fmt.Errorf("component %q: Button.child is required", id)
		}
		if v, exists := c["variant"]; exists {
			s, _ := v.(string)
			if s != "primary" && s != "borderless" {
				return fmt.Errorf("component %q: invalid Button variant %q", id, s)
			}
		}
		if act, exists := c["action"]; exists {
			if err := validateButtonAction(act); err != nil {
				return fmt.Errorf("component %q: action: %w", id, err)
			}
		}
	case "TextField":
		if err := validatePathBinding(c["value"]); err != nil {
			return fmt.Errorf("component %q: value: %w", id, err)
		}
		for _, k := range []string{"label", "placeholder"} {
			if v, exists := c[k]; exists {
				if err := validateStringOrPath(v, false); err != nil {
					return fmt.Errorf("component %q: %s: %w", id, k, err)
				}
			}
		}
		if v, exists := c["variant"]; exists {
			s, _ := v.(string)
			if s != "shortText" && s != "longText" && s != "number" {
				return fmt.Errorf("component %q: invalid TextField variant %q", id, s)
			}
		}
	case "CheckBox":
		if err := validatePathBinding(c["value"]); err != nil {
			return fmt.Errorf("component %q: value: %w", id, err)
		}
		if v, exists := c["label"]; exists {
			if err := validateStringOrPath(v, false); err != nil {
				return fmt.Errorf("component %q: label: %w", id, err)
			}
		}
	case "ChoicePicker":
		if err := validatePathBinding(c["value"]); err != nil {
			return fmt.Errorf("component %q: value: %w", id, err)
		}
		opts, err := asObjectSlice(c["options"])
		if err != nil || len(opts) == 0 || len(opts) > MaxChoiceOptions {
			return fmt.Errorf("component %q: options must have 1..%d items", id, MaxChoiceOptions)
		}
		seen := map[string]bool{}
		for idx, o := range opts {
			lbl, _ := o["label"].(string)
			val, _ := o["value"].(string)
			if strings.TrimSpace(lbl) == "" || len(lbl) > MaxOptionLabelLength {
				return fmt.Errorf("component %q: options[%d].label invalid", id, idx)
			}
			if strings.TrimSpace(val) == "" || seen[val] {
				return fmt.Errorf("component %q: options[%d].value must be non-empty and unique", id, idx)
			}
			seen[val] = true
		}
		if v, exists := c["label"]; exists {
			if err := validateStringOrPath(v, false); err != nil {
				return fmt.Errorf("component %q: label: %w", id, err)
			}
		}
		if v, exists := c["variant"]; exists {
			s, _ := v.(string)
			if s != "mutuallyExclusive" && s != "multipleSelection" {
				return fmt.Errorf("component %q: invalid ChoicePicker variant %q", id, s)
			}
		}
		if v, exists := c["displayStyle"]; exists {
			if _, ok := v.(string); !ok {
				return fmt.Errorf("component %q: displayStyle must be a string", id)
			}
		}
		if v, exists := c["filterable"]; exists {
			if _, ok := v.(bool); !ok {
				return fmt.Errorf("component %q: filterable must be a bool", id)
			}
		}
	}
	return nil
}

func validateButtonAction(v any) error {
	m, ok := v.(map[string]any)
	if !ok {
		return errors.New("must be an object")
	}
	for k := range m {
		if k != "event" {
			return fmt.Errorf("disallowed action key %q", k)
		}
	}
	ev, ok := m["event"].(map[string]any)
	if !ok {
		return errors.New("event must be an object")
	}
	name, _ := ev["name"].(string)
	if !actionNameRe.MatchString(name) {
		return fmt.Errorf("invalid event.name %q", name)
	}
	for k, val := range ev {
		switch k {
		case "name":
		case "userMessage":
			s, ok := val.(string)
			if !ok || len(s) > MaxTextLength {
				return errors.New("event.userMessage must be a string")
			}
		case "context":
			cm, ok := val.(map[string]any)
			if !ok {
				return errors.New("event.context must be an object")
			}
			for ck, cv := range cm {
				if isPathBinding(cv) {
					continue
				}
				if err := validateLiteral(cv, 0); err != nil {
					return fmt.Errorf("event.context.%s: %w", ck, err)
				}
			}
		default:
			return fmt.Errorf("unexpected event key %q", k)
		}
	}
	return nil
}

func isValidPointer(p string) bool {
	return strings.HasPrefix(p, "/") && len(p) <= MaxJSONPointerLength
}

func isPathBinding(v any) bool {
	m, ok := v.(map[string]any)
	if !ok || len(m) != 1 {
		return false
	}
	p, ok := m["@path"].(string)
	return ok && isValidPointer(p)
}

func validatePathBinding(v any) error {
	if !isPathBinding(v) {
		return errors.New("must be a {\"@path\": \"/...\"} binding")
	}
	return nil
}

func validateStringOrPath(v any, required bool) error {
	if v == nil {
		if required {
			return errors.New("required")
		}
		return nil
	}
	if s, ok := v.(string); ok {
		if len(s) > MaxTextLength {
			return fmt.Errorf("string exceeds %d chars", MaxTextLength)
		}
		return nil
	}
	if isPathBinding(v) {
		return nil
	}
	return errors.New("must be a string or {\"@path\": \"/...\"}")
}

func validateLiteral(v any, depth int) error {
	if depth > MaxTreeDepth {
		return errors.New("nesting depth exceeded")
	}
	switch val := v.(type) {
	case nil, bool, float64, int, int64, json.Number:
		return nil
	case string:
		if len(val) > MaxTextLength {
			return fmt.Errorf("string exceeds %d chars", MaxTextLength)
		}
		return nil
	case []any:
		for _, item := range val {
			if err := validateLiteral(item, depth+1); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		for k, item := range val {
			if forbiddenGlobalKeys[k] || strings.HasPrefix(k, "@") {
				return fmt.Errorf("forbidden key %q in literal value", k)
			}
			if err := validateLiteral(item, depth+1); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("unsupported literal type %T", v)
	}
}

func asObjectSlice(v any) ([]map[string]any, error) {
	switch raw := v.(type) {
	case []map[string]any:
		return raw, nil
	case []any:
		out := make([]map[string]any, 0, len(raw))
		for i, item := range raw {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("item[%d] is not an object", i)
			}
			out = append(out, m)
		}
		return out, nil
	default:
		return nil, errors.New("expected array of objects")
	}
}

func asStringSlice(v any) ([]string, error) {
	switch raw := v.(type) {
	case []string:
		return raw, nil
	case []any:
		out := make([]string, 0, len(raw))
		for i, item := range raw {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("item[%d] is not a string", i)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, errors.New("expected array of strings")
	}
}

// SanitizeRunID normalizes a run ID for use in deterministic qa_<id> / ui_<id> surface IDs.
func SanitizeRunID(runID string) string {
	s := strings.ToLower(strings.TrimSpace(runID))
	s = nonAlnumRe.ReplaceAllString(s, "_")
	s = strings.Trim(s, "_")
	if s == "" {
		s = "run"
	}
	if len(s) > 50 {
		s = s[:50]
	}
	return s
}

// SurfaceSnapshot is one validated A2UI surface ready to emit as ACTIVITY_SNAPSHOT.
type SurfaceSnapshot struct {
	SurfaceID  string
	Operations []map[string]any
}

// Payload returns the AG-UI ACTIVITY_SNAPSHOT content payload.
func (s SurfaceSnapshot) Payload() map[string]any {
	return map[string]any{
		"surfaceId":       s.SurfaceID,
		"a2ui_operations": s.Operations,
	}
}

// SurfaceCollector gathers validated A2UI surfaces for a single run, enforcing
// duplicate createSurface hardening, max surfaces per run, and retry limits.
type SurfaceCollector struct {
	mu                sync.Mutex
	runID             string
	allowed           map[string]bool
	createdSurfaceIDs map[string]bool
	surfaces          []SurfaceSnapshot
	qaCount           int
	uiCount           int
	renderFailures    int
}

// NewSurfaceCollector creates a per-run A2UI collector.
func NewSurfaceCollector(runID string, negotiatedComponents []string) *SurfaceCollector {
	return &SurfaceCollector{
		runID:             SanitizeRunID(runID),
		allowed:           ResolveAllowedComponents(negotiatedComponents),
		createdSurfaceIDs: make(map[string]bool),
	}
}

// Surfaces returns a snapshot of all collected surfaces.
func (c *SurfaceCollector) Surfaces() []SurfaceSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]SurfaceSnapshot, len(c.surfaces))
	copy(out, c.surfaces)
	return out
}

// QuestionOption is one choice in ask_user_question.
type QuestionOption struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// AddQuestion builds, validates, and collects an interactive Q&A surface.
func (c *SurfaceCollector) AddQuestion(question string, options []QuestionOption, multiSelect, allowFreeText bool, freeTextLabel string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	question = strings.TrimSpace(question)
	if question == "" || len(question) > MaxQuestionLength {
		return "", fmt.Errorf("question must be 1..%d characters", MaxQuestionLength)
	}
	if len(c.surfaces) >= MaxSurfacesPerRun {
		return "", fmt.Errorf("maximum of %d A2UI surfaces per run reached", MaxSurfacesPerRun)
	}
	if len(options) > MaxChoiceOptions {
		return "", fmt.Errorf("at most %d options are allowed", MaxChoiceOptions)
	}
	if len(options) == 0 && !allowFreeText {
		return "", errors.New("provide options or set allow_free_text=true")
	}

	c.qaCount++
	sid := "qa_" + c.runID
	if c.qaCount > 1 {
		sid = fmt.Sprintf("qa_%s_%d", c.runID, c.qaCount)
	}
	if c.createdSurfaceIDs[sid] {
		return "", fmt.Errorf("A2UI error: surfaceId %q was already created earlier in this run. Use a new surfaceId.", sid)
	}

	children := []string{"q_text"}
	components := []map[string]any{
		{"id": "root", "component": "Card", "child": "layout"},
		{"id": "q_text", "component": "Text", "text": question, "variant": "body"},
	}

	if len(options) > 0 {
		optMaps := make([]any, 0, len(options))
		seen := map[string]bool{}
		for i, o := range options {
			lbl := strings.TrimSpace(o.Label)
			val := strings.TrimSpace(o.Value)
			if val == "" {
				val = fmt.Sprintf("opt_%d", i+1)
			}
			if !optionValueRe.MatchString(val) {
				return "", fmt.Errorf("invalid option value %q", val)
			}
			if lbl == "" || len(lbl) > MaxOptionLabelLength {
				return "", fmt.Errorf("invalid option label at index %d", i)
			}
			if seen[val] {
				return "", fmt.Errorf("duplicate option value %q", val)
			}
			seen[val] = true
			optMaps = append(optMaps, map[string]any{"label": lbl, "value": val})
		}
		variant := "mutuallyExclusive"
		if multiSelect {
			variant = "multipleSelection"
		}
		components = append(components, map[string]any{
			"id":        "choice",
			"component": "ChoicePicker",
			"value":     map[string]any{"@path": "/qa/choice"},
			"variant":   variant,
			"options":   optMaps,
		})
		children = append(children, "choice")
	}

	if allowFreeText {
		lbl := strings.TrimSpace(freeTextLabel)
		if lbl == "" {
			lbl = "Other / details"
		}
		components = append(components, map[string]any{
			"id":        "other",
			"component": "TextField",
			"value":     map[string]any{"@path": "/qa/other"},
			"label":     lbl,
			"variant":   "shortText",
		})
		children = append(children, "other")
	}

	components = append(components,
		map[string]any{"id": "submit_label", "component": "Text", "text": "Submit", "variant": "body"},
		map[string]any{
			"id":        "submit",
			"component": "Button",
			"child":     "submit_label",
			"variant":   "primary",
			"action": map[string]any{
				"event": map[string]any{
					"name":        "sf_qa_submit",
					"userMessage": "Answered the question",
					"context": map[string]any{
						"choice": map[string]any{"@path": "/qa/choice"},
						"other":  map[string]any{"@path": "/qa/other"},
					},
				},
			},
		},
	)
	children = append(children, "submit")
	components = append(components, map[string]any{
		"id":        "layout",
		"component": "Column",
		"children":  children,
	})

	ops := []map[string]any{
		{
			"version": Version,
			"createSurface": map[string]any{
				"surfaceId":  sid,
				"catalogId":  BasicCatalogID,
				"components": components,
				"dataModel": map[string]any{
					"qa": map[string]any{
						"question": question,
						"choice":   []any{},
						"other":    "",
					},
				},
			},
		},
	}

	validatedID, _, err := ValidateOperations(ops, c.allowed)
	if err != nil {
		return "", err
	}
	c.createdSurfaceIDs[validatedID] = true
	c.surfaces = append(c.surfaces, SurfaceSnapshot{SurfaceID: validatedID, Operations: ops})
	return validatedID, nil
}

// AddSurface validates and collects a render_a2ui call (either full operations or shorthand components+dataModel).
func (c *SurfaceCollector) AddSurface(ops []map[string]any, components []map[string]any, dataModel map[string]any) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.surfaces) >= MaxSurfacesPerRun {
		return "", fmt.Errorf("maximum of %d A2UI surfaces per run reached", MaxSurfacesPerRun)
	}

	effective := ops
	if len(effective) == 0 && len(components) > 0 {
		c.uiCount++
		sid := "ui_" + c.runID
		if c.uiCount > 1 {
			sid = fmt.Sprintf("ui_%s_%d", c.runID, c.uiCount)
		}
		createBody := map[string]any{
			"surfaceId":  sid,
			"catalogId":  BasicCatalogID,
			"components": components,
		}
		if dataModel != nil {
			createBody["dataModel"] = dataModel
		}
		effective = []map[string]any{
			{"version": Version, "createSurface": createBody},
		}
	}

	sid, hasCreate, err := ValidateOperations(effective, c.allowed)
	if err != nil {
		c.renderFailures++
		if c.renderFailures > MaxRenderA2UIRetries {
			return "", errors.New("A2UI retry limit reached; respond in plain text instead")
		}
		return "", fmt.Errorf("A2UI validation error: %w", err)
	}
	if hasCreate && c.createdSurfaceIDs[sid] {
		return "", fmt.Errorf("A2UI error: surfaceId '%s' was already created earlier in this run. Use a new surfaceId.", sid)
	}
	if hasCreate {
		c.createdSurfaceIDs[sid] = true
	}
	c.surfaces = append(c.surfaces, SurfaceSnapshot{SurfaceID: sid, Operations: effective})
	return sid, nil
}

// ParseAction parses forwardedProps["a2uiAction"] into a validated SFA2UIAction.
func ParseAction(forwardedProps map[string]any) (*contracts.SFA2UIAction, error) {
	if forwardedProps == nil {
		return nil, nil
	}
	raw, exists := forwardedProps["a2uiAction"]
	if !exists || raw == nil {
		return nil, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, errors.New("invalid a2uiAction payload")
	}
	var action contracts.SFA2UIAction
	if err := json.Unmarshal(b, &action); err != nil {
		return nil, errors.New("invalid a2uiAction payload")
	}
	if strings.TrimSpace(action.UserAction.Name) == "" ||
		strings.TrimSpace(action.UserAction.SurfaceID) == "" ||
		strings.TrimSpace(action.UserAction.SourceComponentID) == "" {
		return nil, errors.New("a2uiAction.userAction requires name, surfaceId, and sourceComponentId")
	}
	return &action, nil
}

// FormatActionMessage renders an SFA2UIAction into the canonical user message
// appended to model input (starting with "[A2UI action]").
func FormatActionMessage(action *contracts.SFA2UIAction) string {
	if action == nil {
		return ""
	}
	if action.UserAction.Name == "sf_qa_skip" {
		return fmt.Sprintf("[A2UI action] The user skipped the question on surface %s.", action.UserAction.SurfaceID)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[A2UI action] name=%s surfaceId=%s sourceComponentId=%s",
		action.UserAction.Name, action.UserAction.SurfaceID, action.UserAction.SourceComponentID)
	if strings.TrimSpace(action.UserAction.UserMessage) != "" {
		fmt.Fprintf(&b, " userMessage=%q", action.UserAction.UserMessage)
	}
	if len(action.UserAction.Context) > 0 {
		if raw, err := json.Marshal(action.UserAction.Context); err == nil {
			fmt.Fprintf(&b, " context=%s", string(raw))
		}
	}
	if len(action.DataModel) > 0 {
		if raw, err := json.Marshal(action.DataModel); err == nil {
			fmt.Fprintf(&b, " dataModel=%s", string(raw))
		}
	}
	return b.String()
}
