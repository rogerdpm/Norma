package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Autumn-27/norma/contracts"
	"github.com/Autumn-27/norma/observability"
)

// CLI exit codes matching agent_harnesses developer CLI:
// 0 = success, 1 = error, 2 = usage error, 3 = approval rejected, 4 = parked awaiting approval.
const (
	exitOK       = 0
	exitError    = 1
	exitUsage    = 2
	exitRejected = 3
	exitParked   = 4
)

type cliOpts struct {
	baseURL   string
	token     string
	transport string
	path      string
	jsonOut   bool
	rawWire   bool
}

func defaultBaseURL() string {
	if v := strings.TrimSpace(os.Getenv("NORMA_BASE_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://localhost:8004"
}

func defaultToken() string {
	if v := strings.TrimSpace(os.Getenv("AGENT_HARNESS_CLI_TOKEN")); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv("NORMA_CLI_TOKEN"))
}

func addCommonFlags(fs *flag.FlagSet, o *cliOpts) {
	fs.StringVar(&o.baseURL, "base-url", defaultBaseURL(), "harness base URL")
	fs.StringVar(&o.token, "token", defaultToken(), "bearer token (env AGENT_HARNESS_CLI_TOKEN)")
	fs.StringVar(&o.transport, "transport", "rest", "transport: rest | agui")
	fs.StringVar(&o.path, "path", "/invocations", "AG-UI endpoint path (/invocations or /api/ag-ui)")
	fs.BoolVar(&o.jsonOut, "json", false, "emit JSON/NDJSON output")
	fs.BoolVar(&o.rawWire, "raw", false, "dump raw HTTP wire traffic on stderr (Authorization redacted)")
}

func routeEcho(method, url, token string) {
	who := "anonymous"
	if token != "" {
		prefix := token
		if len(prefix) > 6 {
			prefix = prefix[:6]
		}
		who = "bearer:" + prefix + "…"
	}
	fmt.Fprintf(os.Stderr, "%s %s as %s\n", strings.ToUpper(method), url, who)
}

func doRequest(o cliOpts, method, path string, headers map[string]string, body []byte) (*http.Response, error) {
	base := strings.TrimRight(strings.TrimSpace(o.baseURL), "/")
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		return nil, fmt.Errorf("invalid base-url %q: must start with http:// or https://", o.baseURL)
	}
	fullURL := base + path
	routeEcho(method, fullURL, o.token)

	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	// #nosec G704 -- Developer CLI intentionally sends requests to user-configured --base-url.
	req, err := http.NewRequest(method, fullURL, bodyReader)
	if err != nil {
		return nil, err
	}
	if o.token != "" {
		req.Header.Set("Authorization", "Bearer "+o.token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if o.rawWire {
		fmt.Fprintf(os.Stderr, ">>> %s %s\n", method, fullURL)
		for k, vals := range req.Header {
			v := strings.Join(vals, ", ")
			if observability.IsSensitiveKey(k) {
				v = "[REDACTED]"
			}
			fmt.Fprintf(os.Stderr, ">>> %s: %s\n", k, v)
		}
		if len(body) > 0 {
			fmt.Fprintf(os.Stderr, "\n%s\n", string(body))
		}
	}
	client := &http.Client{Timeout: 0}
	// #nosec G704 -- Developer CLI intentionally sends requests to user-configured --base-url.
	return client.Do(req)
}

func runPing(args []string) int {
	var o cliOpts
	fs := flag.NewFlagSet("ping", flag.ExitOnError)
	addCommonFlags(fs, &o)
	_ = fs.Parse(args)

	path := "/health/ready"
	if o.transport == "agui" {
		path = "/ping"
	}
	resp, err := doRequest(o, http.MethodGet, path, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return exitError
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	fmt.Println(strings.TrimSpace(string(raw)))
	if resp.StatusCode >= 400 {
		return exitError
	}
	return exitOK
}

func runExecute(args []string) int {
	var o cliOpts
	var sessionID, runID, message, onInterrupt, reason string
	var waitFlag, yesFlag, noFlag bool
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	addCommonFlags(fs, &o)
	fs.StringVar(&sessionID, "session-id", "", "session / thread ID")
	fs.StringVar(&runID, "run-id", "", "run ID")
	fs.StringVar(&message, "message", "", "prompt text")
	fs.BoolVar(&waitFlag, "wait", false, "poll REST run until terminal status")
	fs.StringVar(&onInterrupt, "on-interrupt", "", "AG-UI interrupt mode: prompt | approve | reject | stop")
	fs.BoolVar(&yesFlag, "yes", false, "shorthand for --on-interrupt approve")
	fs.BoolVar(&noFlag, "no", false, "shorthand for --on-interrupt reject")
	fs.StringVar(&reason, "reason", "", "rejection reason")
	_ = fs.Parse(args)

	if strings.TrimSpace(message) == "" {
		fmt.Fprintln(os.Stderr, "error: --message is required")
		return exitUsage
	}
	if sessionID == "" {
		sessionID = "sess-" + cliRandHex(6)
	}
	if runID == "" {
		runID = "run-" + cliRandHex(6)
	}
	if yesFlag {
		onInterrupt = "approve"
	} else if noFlag {
		onInterrupt = "reject"
	}
	if onInterrupt == "" {
		if fi, err := os.Stdin.Stat(); err == nil && (fi.Mode()&os.ModeCharDevice) != 0 {
			onInterrupt = "prompt"
		} else {
			onInterrupt = "stop"
		}
	}

	if o.transport == "agui" {
		return runAGUITurn(o, sessionID, runID, message, nil, onInterrupt, reason)
	}

	payload := contracts.RunRequest{
		AgentID:        "norma",
		RunID:          runID,
		SessionID:      sessionID,
		IdempotencyKey: "idem-" + runID,
		Messages: []contracts.CanonicalMessage{
			{Role: "user", Content: []contracts.ContentPart{{Type: "text", Text: message}}},
		},
	}
	rawBody, _ := json.Marshal(payload)
	resp, err := doRequest(o, http.MethodPost, "/v1/runs", map[string]string{
		"Content-Type": "application/json",
		"X-Session-ID": sessionID,
	}, rawBody)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return exitError
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode >= 400 {
		fmt.Fprintf(os.Stderr, "HTTP %d: %s\n", resp.StatusCode, strings.TrimSpace(string(respBody)))
		return exitError
	}
	fmt.Fprintf(os.Stderr, "session_id=%s run_id=%s\n", sessionID, runID)
	if !waitFlag {
		fmt.Println(strings.TrimSpace(string(respBody)))
		return exitOK
	}

	for {
		time.Sleep(250 * time.Millisecond)
		gResp, err := doRequest(o, http.MethodGet, "/v1/runs/"+runID, map[string]string{"X-Session-ID": sessionID}, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error polling run: %v\n", err)
			return exitError
		}
		gRaw, _ := io.ReadAll(io.LimitReader(gResp.Body, 2<<20))
		_ = gResp.Body.Close()
		var rr contracts.RunResponse
		if err := json.Unmarshal(gRaw, &rr); err != nil {
			fmt.Fprintf(os.Stderr, "error decoding run: %v\n", err)
			return exitError
		}
		if rr.Status.IsTerminal() {
			if o.jsonOut {
				fmt.Println(strings.TrimSpace(string(gRaw)))
			} else if rr.Result != nil {
				fmt.Println(rr.Result.FinalOutput)
			}
			if rr.Status == contracts.StatusCompleted {
				return exitOK
			}
			return exitError
		}
	}
}

func runResume(args []string) int {
	var o cliOpts
	var threadID, interruptID, reason string
	var reject bool
	fs := flag.NewFlagSet("resume", flag.ExitOnError)
	addCommonFlags(fs, &o)
	o.transport = "agui"
	fs.StringVar(&threadID, "thread-id", "", "AG-UI thread ID")
	fs.StringVar(&interruptID, "interrupt-id", "", "interrupt ID to answer")
	fs.BoolVar(&reject, "reject", false, "reject the approval instead of approving")
	fs.StringVar(&reason, "reason", "", "optional rejection reason")
	_ = fs.Parse(args)

	if threadID == "" || interruptID == "" {
		fmt.Fprintln(os.Stderr, "error: --thread-id and --interrupt-id are required")
		return exitUsage
	}
	status := "resolved"
	approved := true
	if reject {
		status = "cancelled"
		approved = false
	}
	resume := []map[string]any{
		{
			"interruptId": interruptID,
			"status":      status,
			"payload":     map[string]any{"approved": approved, "reason": reason},
		},
	}
	return runAGUITurn(o, threadID, "run-"+cliRandHex(6), "", resume, "stop", reason)
}

func runAGUITurn(o cliOpts, threadID, runID, message string, resume []map[string]any, onInterrupt, reason string) int {
	msgs := []map[string]any{}
	if message != "" {
		msgs = append(msgs, map[string]any{"id": "m-" + cliRandHex(4), "role": "user", "content": message})
	}
	bodyMap := map[string]any{
		"threadId":       threadID,
		"runId":          runID,
		"state":          map[string]any{},
		"messages":       msgs,
		"tools":          []any{},
		"context":        []any{},
		"forwardedProps": map[string]any{},
	}
	if len(resume) > 0 {
		bodyMap["resume"] = resume
	}
	rawBody, _ := json.Marshal(bodyMap)
	resp, err := doRequest(o, http.MethodPost, o.path, map[string]string{
		"Content-Type": "application/json",
		"Accept":       "text/event-stream",
	}, rawBody)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return exitError
	}
	defer func() { _ = resp.Body.Close() }()

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var pendingInterrupts []map[string]any
	hadError := resp.StatusCode >= 400
	var textAgg strings.Builder

	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		var ev map[string]any
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			continue
		}
		if o.jsonOut {
			out, _ := json.Marshal(map[string]any{"transport": "agui", "event": ev})
			fmt.Println(string(out))
		}
		switch ev["type"] {
		case "TEXT_MESSAGE_CONTENT":
			delta, _ := ev["delta"].(string)
			textAgg.WriteString(delta)
			if !o.jsonOut {
				fmt.Print(delta)
			}
		case "RUN_ERROR":
			hadError = true
			if !o.jsonOut {
				fmt.Fprintf(os.Stderr, "\n[RUN_ERROR %v] %v\n", ev["code"], ev["message"])
			}
		case "RUN_FINISHED":
			if outcome, ok := ev["outcome"].(map[string]any); ok && outcome["type"] == "interrupt" {
				if intrs, ok := outcome["interrupts"].([]any); ok {
					for _, raw := range intrs {
						if m, ok := raw.(map[string]any); ok {
							pendingInterrupts = append(pendingInterrupts, m)
						}
					}
				}
			}
		}
	}
	if !o.jsonOut && textAgg.Len() > 0 {
		fmt.Println()
	}

	if o.jsonOut {
		var ids []string
		for _, p := range pendingInterrupts {
			if id, ok := p["id"].(string); ok {
				ids = append(ids, id)
			}
		}
		agg, _ := json.Marshal(map[string]any{
			"transport": "agui",
			"aggregate": map[string]any{
				"threadId":     threadID,
				"runId":        runID,
				"text":         textAgg.String(),
				"interruptIds": ids,
			},
		})
		fmt.Println(string(agg))
	}

	if hadError {
		return exitError
	}
	if len(pendingInterrupts) == 0 {
		return exitOK
	}

	if onInterrupt == "stop" {
		for _, p := range pendingInterrupts {
			fmt.Fprintf(os.Stderr, "parked: thread_id=%s interrupt_id=%v message=%v\n", threadID, p["id"], p["message"])
		}
		return exitParked
	}

	nextResume := make([]map[string]any, 0, len(pendingInterrupts))
	rejectedAny := false
	reader := bufio.NewReader(os.Stdin)
	for _, p := range pendingInterrupts {
		id, _ := p["id"].(string)
		approved := false
		switch onInterrupt {
		case "approve":
			approved = true
		case "reject":
			approved = false
		default: // prompt
			fmt.Fprintf(os.Stderr, "\n%v [y/N]: ", p["message"])
			ans, _ := reader.ReadString('\n')
			ans = strings.ToLower(strings.TrimSpace(ans))
			approved = ans == "y" || ans == "yes"
		}
		status := "resolved"
		if !approved {
			status = "cancelled"
			rejectedAny = true
		}
		nextResume = append(nextResume, map[string]any{
			"interruptId": id,
			"status":      status,
			"payload":     map[string]any{"approved": approved, "reason": reason},
		})
	}
	code := runAGUITurn(o, threadID, "run-"+cliRandHex(6), "", nextResume, onInterrupt, reason)
	if rejectedAny && code != exitOK {
		return exitRejected
	}
	return code
}

func runRuns(args []string) int {
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: norma runs show|cancel RUN_ID --session-id SESSION_ID")
		return exitUsage
	}
	action := args[0]
	runID := args[1]
	var o cliOpts
	var sessionID string
	fs := flag.NewFlagSet("runs "+action, flag.ExitOnError)
	addCommonFlags(fs, &o)
	fs.StringVar(&sessionID, "session-id", "", "session ID")
	_ = fs.Parse(args[2:])
	if sessionID == "" {
		fmt.Fprintln(os.Stderr, "error: --session-id is required")
		return exitUsage
	}

	method, path := http.MethodGet, "/v1/runs/"+runID
	if action == "cancel" {
		method, path = http.MethodPost, "/v1/runs/"+runID+"/cancel"
	} else if action != "show" {
		fmt.Fprintf(os.Stderr, "unknown runs subcommand: %s\n", action)
		return exitUsage
	}
	resp, err := doRequest(o, method, path, map[string]string{"X-Session-ID": sessionID}, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return exitError
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	fmt.Println(strings.TrimSpace(string(raw)))
	if resp.StatusCode >= 400 {
		return exitError
	}
	return exitOK
}

func cliRandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
