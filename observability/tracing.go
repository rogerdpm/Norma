package observability

import (
	"fmt"
	"sync"
	"time"
)

// Metric names matching agent_harnesses observability/tracing.py.
const (
	MetricRunCount        = "agent.run.count"
	MetricRunSuccess      = "agent.run.success"
	MetricRunError        = "agent.run.error"
	MetricRunCancellation = "agent.run.cancellation"
	MetricRunLatencyMS    = "agent.run.latency_ms"
	MetricToolCallCount   = "agent.tool.call.count"
	MetricRunRetryCount   = "agent.run.retry.count"
	MetricRunTimeoutCount = "agent.run.timeout.count"
	MetricCheckpointCount = "agent.checkpoint.count"
)

var allowedTraceFields = map[string]bool{
	"tenant_id":  true,
	"session_id": true,
	"run_id":     true,
	"adapter":    true,
	"model":      true,
	"tool":       true,
	"policy":     true,
	"latency_ms": true,
}

var allowedOperationAttrs = map[string]bool{
	"mcp.server":       true,
	"mcp.tool":         true,
	"duration_ms":      true,
	"is_error":         true,
	"operation.status": true,
}

var allowedLLMStatuses = map[string]bool{
	"ok":               true,
	"auth_error":       true,
	"rate_limited":     true,
	"transport_error":  true,
	"protocol_error":   true,
	"capability_error": true,
	"closed":           true,
	"unknown_error":    true,
}

var allowedRunStatuses = map[string]bool{
	"started":      true,
	"success":      true,
	"error":        true,
	"cancelled":    true,
	"cancellation": true,
}

var allowedToolOutcomes = map[string]bool{
	"started":   true,
	"completed": true,
	"success":   true,
	"error":     true,
	"cancelled": true,
	"timeout":   true,
}

var allowedCheckpointActions = map[string]bool{
	"created":  true,
	"restored": true,
	"deleted":  true,
	"failed":   true,
}

// SetupTracing returns the standard resource attribute map for a harness service.
func SetupTracing(serviceName, environment string) map[string]string {
	res := map[string]string{"service.name": serviceName}
	if environment != "" {
		res["deployment.environment"] = environment
	}
	return res
}

// NormalizedTraceFields filters fields through the strict 8-field allowlist,
// silently dropping prompts, tokens, tool payloads, or any unlisted keys.
func NormalizedTraceFields(fields map[string]any) map[string]any {
	out := make(map[string]any, len(allowedTraceFields))
	for k, v := range fields {
		if allowedTraceFields[k] && v != nil {
			out[k] = Redact(v)
		}
	}
	return out
}

// Span captures bounded, secret-safe span telemetry without ever storing raw
// exception messages or prompt/tool payloads.
type Span struct {
	Name       string
	Attributes map[string]any
	StartTime  time.Time
	EndTime    time.Time
	IsError    bool
	Status     string
}

// StartOperationSpan validates attributes against the operation span allowlist.
func StartOperationSpan(name string, attrs map[string]any) (*Span, error) {
	clean := make(map[string]any, len(attrs)+2)
	for k, v := range attrs {
		if !allowedOperationAttrs[k] {
			return nil, fmt.Errorf("observability: disallowed operation span attribute %q", k)
		}
		if !isPrimitive(v) {
			return nil, fmt.Errorf("observability: operation span attribute %q must be primitive", k)
		}
		clean[k] = v
	}
	return &Span{Name: name, Attributes: clean, StartTime: time.Now()}, nil
}

// End closes an operation span, recording duration_ms and is_error without
// attaching raw error messages.
func (s *Span) End(err error) {
	s.EndTime = time.Now()
	s.Attributes["duration_ms"] = float64(s.EndTime.Sub(s.StartTime).Microseconds()) / 1000.0
	if err != nil {
		s.IsError = true
		s.Attributes["is_error"] = true
	} else if _, ok := s.Attributes["is_error"]; !ok {
		s.Attributes["is_error"] = false
	}
}

// StartLLMSpan creates a bounded span for an LLM call (dropping any payload fields).
func StartLLMSpan(operation, gatewayName, backend, alias, gatewayModel string) *Span {
	return &Span{
		Name:      operation,
		StartTime: time.Now(),
		Attributes: map[string]any{
			"llm.gateway_name":  gatewayName,
			"llm.backend":       backend,
			"llm.alias":         alias,
			"llm.gateway_model": gatewayModel,
		},
	}
}

// RecordLLMUsage records token usage and latency on an LLM span.
func (s *Span) RecordLLMUsage(promptTokens, completionTokens, totalTokens int, latencyMS float64) {
	s.Attributes["llm.usage.prompt_tokens"] = promptTokens
	s.Attributes["llm.usage.completion_tokens"] = completionTokens
	s.Attributes["llm.usage.total_tokens"] = totalTokens
	s.Attributes["llm.latency_ms"] = latencyMS
}

// RecordLLMStatus sets llm.status from the strict 8-value allowlist.
func (s *Span) RecordLLMStatus(status string) error {
	if !allowedLLMStatuses[status] {
		return fmt.Errorf("observability: invalid llm.status %q", status)
	}
	s.Status = status
	s.Attributes["llm.status"] = status
	if status != "ok" {
		s.IsError = true
	}
	return nil
}

func isPrimitive(v any) bool {
	switch v.(type) {
	case string, bool, int, int32, int64, uint, uint32, uint64, float32, float64:
		return true
	default:
		return false
	}
}

// Metrics stores thread-safe, bounded-cardinality operational counters.
// High-cardinality identifiers (tenant_id, session_id, run_id) are never allowed.
type Metrics struct {
	mu          sync.RWMutex
	counters    map[string]int64
	latenciesMS []float64
}

// NewMetrics creates an empty bounded Metrics registry.
func NewMetrics() *Metrics {
	return &Metrics{counters: make(map[string]int64)}
}

// RecordRun increments agent.run.count with a bounded status label.
func (m *Metrics) RecordRun(status string) error {
	if !allowedRunStatuses[status] {
		return fmt.Errorf("observability: invalid run status %q", status)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counters[MetricRunCount+":"+status]++
	switch status {
	case "success":
		m.counters[MetricRunSuccess]++
	case "error":
		m.counters[MetricRunError]++
	case "cancelled", "cancellation":
		m.counters[MetricRunCancellation]++
	}
	return nil
}

// RecordRunLatency records a run duration in milliseconds.
func (m *Metrics) RecordRunLatency(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.latenciesMS) >= 10000 {
		m.latenciesMS = m.latenciesMS[1:]
	}
	m.latenciesMS = append(m.latenciesMS, float64(d.Microseconds())/1000.0)
}

// RecordToolCall increments agent.tool.call.count with a bounded outcome label.
func (m *Metrics) RecordToolCall(outcome string) error {
	if !allowedToolOutcomes[outcome] {
		return fmt.Errorf("observability: invalid tool outcome %q", outcome)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counters[MetricToolCallCount+":"+outcome]++
	return nil
}

// RecordRetry increments agent.run.retry.count.
func (m *Metrics) RecordRetry() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counters[MetricRunRetryCount]++
}

// RecordTimeout increments agent.run.timeout.count.
func (m *Metrics) RecordTimeout() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counters[MetricRunTimeoutCount]++
}

// RecordCheckpoint increments agent.checkpoint.count with a bounded action label.
func (m *Metrics) RecordCheckpoint(action string) error {
	if !allowedCheckpointActions[action] {
		return fmt.Errorf("observability: invalid checkpoint action %q", action)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counters[MetricCheckpointCount+":"+action]++
	return nil
}

// Snapshot returns a copy of all counter values.
func (m *Metrics) Snapshot() map[string]int64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]int64, len(m.counters))
	for k, v := range m.counters {
		out[k] = v
	}
	return out
}
