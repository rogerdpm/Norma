package agui

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/contracts"
)

type fakeHarness struct {
	runFn func(ctx context.Context, task contracts.HarnessTask, onApproval contracts.ApprovalFunc) (<-chan contracts.HarnessEvent, error)
}

func (f *fakeHarness) Start(ctx context.Context, task contracts.HarnessTask, onApproval contracts.ApprovalFunc) (<-chan contracts.HarnessEvent, error) {
	return f.runFn(ctx, task, onApproval)
}
func (f *fakeHarness) Cancel(string) error { return nil }

func parseSSEFrames(t *testing.T, body string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &m); err != nil {
			t.Fatalf("invalid SSE JSON %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

func TestAGUIInterruptResumeAndPing(t *testing.T) {
	h := &fakeHarness{
		runFn: func(ctx context.Context, task contracts.HarnessTask, onApproval contracts.ApprovalFunc) (<-chan contracts.HarnessEvent, error) {
			ch := make(chan contracts.HarnessEvent, 8)
			go func() {
				defer close(ch)
				ch <- contracts.HarnessEvent{Kind: contracts.EventToolStart, ToolCallID: "tc-1", ToolName: "write_file", Arguments: map[string]any{"path": "a.txt"}}
				dec, err := onApproval(ctx, "apr-1", "write_file", map[string]any{"path": "a.txt"})
				if err != nil || !dec.Approved {
					ch <- contracts.HarnessEvent{Kind: contracts.EventError, ErrorMsg: "Tool call denied by policy.", Category: "policy"}
					return
				}
				ch <- contracts.HarnessEvent{Kind: contracts.EventToolEnd, ToolCallID: "tc-1", ToolName: "write_file", Summary: "wrote a.txt"}
				ch <- contracts.HarnessEvent{Kind: contracts.EventTextDelta, TextDelta: "Done!"}
				ch <- contracts.HarnessEvent{Kind: contracts.EventCompleted}
			}()
			return ch, nil
		},
	}

	cfg := DefaultConfig()
	cfg.InterruptSettle = 10 * time.Millisecond
	hub := NewHub(h, cfg)
	mux := http.NewServeMux()
	Mount(mux, hub, cfg, MountDeps{
		ResolvePrincipal: func(r *http.Request) (contracts.AuthorizationContext, error) {
			auth := r.Header.Get("Authorization")
			if !strings.HasPrefix(auth, "Bearer test-") {
				return contracts.AuthorizationContext{}, UnauthorizedError("")
			}
			tenant := strings.TrimPrefix(auth, "Bearer test-")
			return contracts.AuthorizationContext{TenantID: tenant, PrincipalID: "user-" + tenant, AuthMode: "test"}, nil
		},
		BuildTask: func(p contracts.AuthorizationContext, in RunAgentInput, msgs []contracts.HarnessMessage, sf *contracts.SFRuntimeConfig, act *contracts.SFA2UIAction) (contracts.HarnessTask, error) {
			return contracts.HarnessTask{RunID: in.RunID, SessionID: in.ThreadID, TenantID: p.TenantID, PrincipalID: p.PrincipalID, Messages: msgs, SFRuntime: sf, A2UIAction: act}, nil
		},
	})

	// 1. Ping idle -> Healthy
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ping", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"Healthy"`) {
		t.Fatalf("ping idle = %d %s", rec.Code, rec.Body.String())
	}

	// 2. Start turn -> pauses at interrupt
	reqBody := `{"threadId":"t1","runId":"r1","state":{},"messages":[{"id":"m1","role":"user","content":"write file"}],"tools":[],"context":[],"forwardedProps":{}}`
	req := httptest.NewRequest(http.MethodPost, "/invocations", bytes.NewBufferString(reqBody))
	req.Header.Set("Authorization", "Bearer test-tenant-a")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("start = %d %s", rec.Code, rec.Body.String())
	}
	frames := parseSSEFrames(t, rec.Body.String())
	last := frames[len(frames)-1]
	if last["type"] != "RUN_FINISHED" || last["outcome"].(map[string]any)["type"] != "interrupt" {
		t.Fatalf("expected interrupt RUN_FINISHED, got %v", last)
	}

	// 3. Ping while parked -> HealthyBusy
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ping", nil))
	if !strings.Contains(rec.Body.String(), `"HealthyBusy"`) {
		t.Fatalf("ping parked = %s, want HealthyBusy", rec.Body.String())
	}

	// 4. Cross-tenant resume -> 403 ACCESS_DENIED
	resumeBody := `{"threadId":"t1","runId":"r2","state":{},"messages":[],"tools":[],"context":[],"forwardedProps":{},"resume":[{"interruptId":"apr-1","status":"resolved","payload":{"approved":true}}]}`
	req = httptest.NewRequest(http.MethodPost, "/api/ag-ui", bytes.NewBufferString(resumeBody))
	req.Header.Set("Authorization", "Bearer test-tenant-b")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-tenant resume = %d, want 403", rec.Code)
	}

	// 5. Same-tenant resume -> completes with text and success
	req = httptest.NewRequest(http.MethodPost, "/api/ag-ui", bytes.NewBufferString(resumeBody))
	req.Header.Set("Authorization", "Bearer test-tenant-a")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("resume = %d %s", rec.Code, rec.Body.String())
	}
	frames = parseSSEFrames(t, rec.Body.String())
	last = frames[len(frames)-1]
	if last["type"] != "RUN_FINISHED" || last["outcome"].(map[string]any)["type"] != "success" {
		t.Fatalf("expected success RUN_FINISHED, got %v", last)
	}
}
