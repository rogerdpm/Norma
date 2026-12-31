package agui

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Autumn-27/norma/a2ui"
	"github.com/Autumn-27/norma/contracts"
)

const maxAGUIRequestBytes = 4 << 20 // 4 MiB

// PrincipalResolver authenticates an incoming AG-UI HTTP request.
type PrincipalResolver func(r *http.Request) (contracts.AuthorizationContext, error)

// TaskBuilder constructs a HarnessTask for an authenticated AG-UI request.
type TaskBuilder func(
	principal contracts.AuthorizationContext,
	input RunAgentInput,
	messages []contracts.HarnessMessage,
	sfRuntime *contracts.SFRuntimeConfig,
	a2uiAction *contracts.SFA2UIAction,
) (contracts.HarnessTask, error)

// MountDeps wires identity verification and task building into the AG-UI HTTP routes.
type MountDeps struct {
	ResolvePrincipal PrincipalResolver
	BuildTask        TaskBuilder
}

// Mount registers GET /ping, POST /invocations, and POST <APIPrefix> (default /api/ag-ui).
func Mount(mux *http.ServeMux, hub *Hub, cfg Config, deps MountDeps) {
	cfg = cfg.withDefaults()
	mux.HandleFunc("GET /ping", func(w http.ResponseWriter, _ *http.Request) {
		status := "Healthy"
		if hub.Busy() {
			status = "HealthyBusy"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": status})
	})

	handler := newInvocationsHandler(hub, cfg, deps)
	mux.HandleFunc("POST /invocations", handler)
	if cfg.APIPrefix != "" && cfg.APIPrefix != "-" {
		prefix := cfg.APIPrefix
		if !strings.HasPrefix(prefix, "/") {
			prefix = "/" + prefix
		}
		mux.HandleFunc("POST "+prefix, handler)
	}
}

func newInvocationsHandler(hub *Hub, cfg Config, deps MountDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		principal, err := deps.ResolvePrincipal(r)
		if err != nil {
			writeAGUIError(w, err)
			return
		}

		body, err := io.ReadAll(io.LimitReader(r.Body, maxAGUIRequestBytes+1))
		if err != nil {
			writeAGUIError(w, ValidationFailedError("Could not read request body."))
			return
		}
		if len(body) > maxAGUIRequestBytes {
			writeAGUIError(w, ValidationFailedError("Request body too large."))
			return
		}
		var input RunAgentInput
		if err := json.Unmarshal(body, &input); err != nil {
			writeAGUIError(w, ValidationFailedError("Invalid JSON request body."))
			return
		}

		sfRuntime, err := ParseSFRuntime(input.ForwardedProps)
		if err != nil {
			writeAGUIError(w, err)
			return
		}
		a2uiAction, err := a2ui.ParseAction(input.ForwardedProps)
		if err != nil {
			writeAGUIError(w, ValidationFailedError(err.Error()))
			return
		}

		// Resolve thread_id and run_id in exact agent_harnesses precedence order.
		threadID := firstNonEmpty(
			input.ThreadID,
			sfSessionID(sfRuntime),
			r.Header.Get(HeaderSFSession),
			r.Header.Get(HeaderAgentCoreSession),
			"thread-"+randomHex(8),
		)
		runID := firstNonEmpty(
			input.RunID,
			r.Header.Get(HeaderSFRun),
			"run-"+randomHex(8),
		)
		input.ThreadID = threadID
		input.RunID = runID

		stateless := sfRuntime != nil && sfRuntime.StatelessHistory

		var feed *Feed
		if !stateless {
			if decisions, isResume, derr := ExtractResumeDecisions(input); derr != nil {
				writeAGUIError(w, derr)
				return
			} else if isResume {
				feed, err = hub.Resume(principal, threadID, runID, input.ParentRunID, decisions)
				if err != nil {
					writeAGUIError(w, err)
					return
				}
			}
		}

		if feed == nil {
			var msgs []contracts.HarnessMessage
			if stateless {
				msgs, err = SFRuntimeMessages(input, a2uiAction != nil)
			} else if hub.ThreadExists(threadID) {
				msgs, err = LatestUserMessage(input)
			} else {
				msgs, err = TextMessages(input)
			}
			if err != nil {
				writeAGUIError(w, err)
				return
			}
			task, err := deps.BuildTask(principal, input, msgs, sfRuntime, a2uiAction)
			if err != nil {
				writeAGUIError(w, err)
				return
			}
			feed, err = hub.Start(principal, threadID, runID, input.ParentRunID, task)
			if err != nil {
				writeAGUIError(w, err)
				return
			}
		}
		defer feed.Close()

		streamFeed(w, r, feed, cfg)
	}
}

func sfSessionID(sf *contracts.SFRuntimeConfig) string {
	if sf == nil {
		return ""
	}
	return sf.SessionID
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func writeAGUIError(w http.ResponseWriter, err error) {
	var aerr *AGUIError
	if !errors.As(err, &aerr) {
		aerr = InternalError("")
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(aerr.StatusCode)
	frame := map[string]any{
		"type":    "RUN_ERROR",
		"message": aerr.Message,
		"code":    aerr.Code,
	}
	_ = writeSSEFrame(w, frame)
}

func writeSSEFrame(w io.Writer, payload map[string]any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "data: %s\n\n", b)
	return err
}

func streamFeed(w http.ResponseWriter, r *http.Request, feed *Feed, cfg Config) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	flusher, canFlush := w.(http.Flusher)
	flush := func() {
		if canFlush {
			flusher.Flush()
		}
	}

	emit := func(frame map[string]any) bool {
		if err := writeSSEFrame(w, frame); err != nil {
			return false
		}
		flush()
		return true
	}

	// First event is always RUN_STARTED.
	startEv := map[string]any{
		"type":     "RUN_STARTED",
		"threadId": feed.threadID,
		"runId":    feed.runID,
	}
	if feed.parentID != "" {
		startEv["parentRunId"] = feed.parentID
	}
	if !emit(startEv) {
		return
	}

	var openMsgID string
	msgCounter := 0
	closeText := func() bool {
		if openMsgID == "" {
			return true
		}
		id := openMsgID
		openMsgID = ""
		return emit(map[string]any{"type": "TEXT_MESSAGE_END", "messageId": id})
	}

	itemCh := make(chan struct {
		item FeedItem
		ok   bool
		err  error
	}, 1)
	readNext := func() {
		go func() {
			it, ok, err := feed.Next(r.Context())
			itemCh <- struct {
				item FeedItem
				ok   bool
				err  error
			}{it, ok, err}
		}()
	}
	readNext()

	pingTicker := time.NewTicker(cfg.SSEPingInterval)
	defer pingTicker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-pingTicker.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			flush()
		case res := <-itemCh:
			if res.err != nil {
				return
			}
			if !res.ok {
				if !closeText() {
					return
				}
				_ = emit(map[string]any{
					"type":    "RUN_ERROR",
					"message": "The run ended unexpectedly.",
					"code":    "INTERNAL_ERROR",
				})
				return
			}

			// Interrupt terminal event.
			if len(res.item.Approvals) > 0 {
				if !closeText() {
					return
				}
				interrupts := make([]map[string]any, 0, len(res.item.Approvals))
				for _, p := range res.item.Approvals {
					intr := map[string]any{
						"id":        p.ID,
						"reason":    "tool_call",
						"message":   "Approval required for " + p.ToolName,
						"expiresAt": p.ExpiresAt.UTC().Format(time.RFC3339),
						"responseSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"approved": map[string]any{"type": "boolean"},
								"reason":   map[string]any{"type": "string"},
							},
							"required": []string{"approved"},
						},
						"metadata": map[string]any{
							"tool_name": p.ToolName,
							"arguments": p.Arguments,
						},
					}
					if p.ToolCallID != "" {
						intr["toolCallId"] = p.ToolCallID
					}
					interrupts = append(interrupts, intr)
				}
				_ = emit(map[string]any{
					"type":     "RUN_FINISHED",
					"threadId": feed.threadID,
					"runId":    feed.runID,
					"outcome": map[string]any{
						"type":       "interrupt",
						"interrupts": interrupts,
					},
				})
				return
			}

			ev := res.item.Event
			if ev == nil {
				readNext()
				continue
			}

			switch ev.Kind {
			case contracts.EventTextDelta:
				if ev.TextDelta != "" {
					if openMsgID == "" {
						msgCounter++
						openMsgID = fmt.Sprintf("%s-msg-%d", feed.runID, msgCounter)
						if !emit(map[string]any{"type": "TEXT_MESSAGE_START", "messageId": openMsgID, "role": "assistant"}) {
							return
						}
					}
					if !emit(map[string]any{"type": "TEXT_MESSAGE_CONTENT", "messageId": openMsgID, "delta": ev.TextDelta}) {
						return
					}
				}
			case contracts.EventToolStart:
				if !closeText() {
					return
				}
				callID := ev.ToolCallID
				if callID == "" {
					callID = feed.runID + "-call"
				}
				if !emit(map[string]any{"type": "TOOL_CALL_START", "toolCallId": callID, "toolCallName": ev.ToolName}) {
					return
				}
				if ev.Arguments != nil {
					if raw, err := json.Marshal(ev.Arguments); err == nil {
						if !emit(map[string]any{"type": "TOOL_CALL_ARGS", "toolCallId": callID, "delta": string(raw)}) {
							return
						}
					}
				}
				if !emit(map[string]any{"type": "TOOL_CALL_END", "toolCallId": callID}) {
					return
				}
			case contracts.EventToolEnd:
				callID := ev.ToolCallID
				if callID == "" {
					callID = feed.runID + "-call"
				}
				if !emit(map[string]any{
					"type":       "TOOL_CALL_RESULT",
					"messageId":  fmt.Sprintf("%s-tool-%s", feed.runID, callID),
					"toolCallId": callID,
					"content":    ev.Summary,
				}) {
					return
				}
			case contracts.EventA2UISurface:
				if ev.A2UI != nil {
					if !closeText() {
						return
					}
					sid, _ := ev.A2UI["surfaceId"].(string)
					if sid != "" {
						if !emit(map[string]any{
							"type":         "ACTIVITY_SNAPSHOT",
							"messageId":    "a2ui:" + sid,
							"activityType": a2ui.ActivityType,
							"replace":      true,
							"content":      map[string]any{"a2ui_operations": ev.A2UI["a2ui_operations"]},
						}) {
							return
						}
					}
				}
			case contracts.EventCompleted:
				if !closeText() {
					return
				}
				_ = emit(map[string]any{
					"type":     "RUN_FINISHED",
					"threadId": feed.threadID,
					"runId":    feed.runID,
					"outcome":  map[string]any{"type": "success"},
				})
				return
			case contracts.EventError:
				if !closeText() {
					return
				}
				rawCat := strings.TrimSpace(ev.Category)
				code := strings.ToUpper(rawCat)
				if rawCat == "git_checkout_failed" {
					code = "git_checkout_failed"
				}
				if code == "" {
					code = "AGENT_ERROR"
				}
				msg := ev.ErrorMsg
				if msg == "" {
					msg = "An internal error occurred."
				}
				_ = emit(map[string]any{
					"type":    "RUN_ERROR",
					"message": msg,
					"code":    code,
				})
				return
			}
			readNext()
		}
	}
}
