package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/contracts"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/runtime"
)

var (
	e2eNormaBinOnce sync.Once
	e2eNormaBin     string
	e2eNormaErr     error
)

func buildE2ENormaBin(t *testing.T) string {
	t.Helper()
	e2eNormaBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "norma-e2e-bin-*")
		if err != nil {
			e2eNormaErr = err
			return
		}
		bin := filepath.Join(dir, "norma")
		cmd := exec.Command("go", "build", "-o", bin, "../cmd/norma")
		if out, err := cmd.CombinedOutput(); err != nil {
			e2eNormaErr = err
			_ = out
			return
		}
		e2eNormaBin = bin
	})
	if e2eNormaErr != nil {
		t.Fatalf("build cmd/norma: %v", e2eNormaErr)
	}
	return e2eNormaBin
}

func newE2EGitProxy(t *testing.T, connID, validToken string, forceStatus int) (*httptest.Server, string) {
	t.Helper()
	root := t.TempDir()
	execPathOut, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Fatalf("git --exec-path: %v", err)
	}
	backendBin := filepath.Join(strings.TrimSpace(string(execPathOut)), "git-http-backend")

	seed := func(fullName, file, content string) {
		bare := filepath.Join(root, filepath.FromSlash(fullName)+".git")
		if err := os.MkdirAll(bare, 0o755); err != nil {
			t.Fatal(err)
		}
		runGitTest(t, bare, "init", "--bare")
		runGitTest(t, bare, "config", "http.receivepack", "true")
		runGitTest(t, bare, "symbolic-ref", "HEAD", "refs/heads/main")
		work := t.TempDir()
		runGitTest(t, work, "init")
		runGitTest(t, work, "config", "user.name", "Seed")
		runGitTest(t, work, "config", "user.email", "seed@example.com")
		runGitTest(t, work, "checkout", "-B", "main")
		if err := os.WriteFile(filepath.Join(work, file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitTest(t, work, "add", "-A")
		runGitTest(t, work, "commit", "-m", "initial")
		runGitTest(t, work, "remote", "add", "origin", bare)
		runGitTest(t, work, "push", "origin", "main")
	}
	seed("acme/api", "README.md", "helo api\n")
	seed("acme/docs", "GUIDE.md", "docs\n")

	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+validToken))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != wantAuth {
			w.Header().Set("WWW-Authenticate", `Basic realm="stub"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		if forceStatus != 0 {
			http.Error(w, http.StatusText(forceStatus), forceStatus)
			return
		}
		prefix := "/v1/connectors/git-" + connID + "/"
		if !strings.HasPrefix(r.URL.Path, prefix) {
			http.NotFound(w, r)
			return
		}
		gitPath := "/" + strings.TrimPrefix(r.URL.Path, prefix)
		body, _ := io.ReadAll(r.Body)
		r2 := r.Clone(r.Context())
		r2.Body = io.NopCloser(bytes.NewReader(body))
		r2.ContentLength = int64(len(body))
		r2.TransferEncoding = nil
		r2.URL.Path = gitPath
		(&cgi.Handler{
			Path: backendBin,
			Env: []string{
				"GIT_PROJECT_ROOT=" + root,
				"GIT_HTTP_EXPORT_ALL=1",
				"PATH_INFO=" + gitPath,
				"REMOTE_USER=stub",
				"REMOTE_ADDR=127.0.0.1",
			},
		}).ServeHTTP(w, r2)
	}))
	t.Cleanup(srv.Close)
	return srv, root
}

func runGitTest(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, string(out))
	}
}

func TestAGUI_GitNoReposAndValidationCompatibility(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.ServiceToken = "svc-tok"

	for _, tc := range []struct {
		name     string
		gitField string
	}{
		{"missing_git", ""},
		{"null_git", `,"git":null`},
		{"empty_repositories", `,"git":{"version":1,"proxy_base_url":"http://127.0.0.1:8081/v1/connectors","repositories":[],"identity":{"mode":"app","name":"bot","email":"b@e.com"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp := &scriptedProvider{}
			nh := runtime.NewNormaHarness(cfg, nil).WithProviderFactory(func(runtime.Config, contracts.HarnessTask) (llm.Provider, error) {
				return sp, nil
			})
			srv, err := New(Options{Config: cfg, Harness: nh})
			if err != nil {
				t.Fatal(err)
			}
			body := `{
				"threadId":"s1","runId":"r1","state":{},"tools":[],"context":[],
				"messages":[{"id":"m1","role":"user","content":"hello"}],
				"forwardedProps":{"sf_runtime":{
					"session_id":"s1","model":"m","gateway_base_url":"http://127.0.0.1:8081/v1",
					"session_token":"tok-1","stateless_history":true` + tc.gitField + `
				}}
			}`
			req := httptest.NewRequest(http.MethodPost, "/invocations", bytes.NewBufferString(body))
			req.Header.Set("Authorization", "Bearer svc-tok")
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: status=%d body=%s", tc.name, rec.Code, rec.Body.String())
			}
			if len(sp.seen) != 1 {
				t.Fatalf("expected 1 model call, got %d", len(sp.seen))
			}
			for _, td := range sp.seen[0].Tools {
				if strings.HasPrefix(td.Name, "git_") {
					t.Errorf("%s: git tool %q should not be registered", tc.name, td.Name)
				}
			}
			if strings.Contains(strings.Join(sp.seen[0].System, "\n"), "Repositories checked out for this run") {
				t.Errorf("%s: git prompt section should not be added", tc.name)
			}
		})
	}

	// Invalid git payload -> HTTP 400 before contacting model.
	sp := &scriptedProvider{}
	nh := runtime.NewNormaHarness(cfg, nil).WithProviderFactory(func(runtime.Config, contracts.HarnessTask) (llm.Provider, error) {
		return sp, nil
	})
	srv, err := New(Options{Config: cfg, Harness: nh})
	if err != nil {
		t.Fatal(err)
	}
	for _, badGit := range []string{
		`"not-an-object"`,
		`{"version":2,"proxy_base_url":"http://127.0.0.1/v1","repositories":[],"identity":{"mode":"app","name":"b","email":"b@e.com"}}`,
		`{"version":1,"proxy_base_url":"http://127.0.0.1/v1"}`,
		`{"version":1,"proxy_base_url":"http://127.0.0.1/v1","repositories":[{"id":"r1","connection_id":"c1","host":"github.com","full_name":"acme/api","clone_url":"https://github.com/acme/api.git","api_base_url":"http://127.0.0.1/v1","default_branch":"main","access":"write","checkout_dir":"api"}],"identity":{"mode":"app","name":"b","email":"b@e.com"}}`,
	} {
		body := `{
			"threadId":"s1","runId":"r1","state":{},"tools":[],"context":[],
			"messages":[{"id":"m1","role":"user","content":"hello"}],
			"forwardedProps":{"sf_runtime":{
				"session_id":"s1","model":"m","gateway_base_url":"http://127.0.0.1:8081/v1",
				"session_token":"secret-do-not-echo","stateless_history":true,
				"git":` + badGit + `
			}}
		}`
		req := httptest.NewRequest(http.MethodPost, "/invocations", bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer svc-tok")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("bad git %s -> status %d, want 400", badGit, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "secret-do-not-echo") {
			t.Errorf("session token leaked in 400 response: %s", rec.Body.String())
		}
		if len(sp.seen) != 0 {
			t.Errorf("model should not be contacted on invalid git payload")
		}
	}
}

func TestAGUI_GitEndToEndWithA2UIAndWritePush(t *testing.T) {
	bin := buildE2ENormaBin(t)
	tok := "e2e-eddsa-session-token-555"
	proxy, bareRoot := newE2EGitProxy(t, "gitc_e2e", tok, 0)
	proxyBase := proxy.URL + "/v1/connectors"

	for _, a2uiEnabled := range []bool{false, true} {
		name := "a2ui_off"
		if a2uiEnabled {
			name = "a2ui_on"
		}
		t.Run(name, func(t *testing.T) {
			wsRoot := t.TempDir()
			cfg := newTestConfig(t)
			cfg.WorkspaceRoot = wsRoot
			cfg.ServiceToken = "svc-tok"
			cfg.GitCredentialHelper = bin + " git-credential-helper"

			sp := &scriptedProvider{
				turns: []func(llm.CompletionRequest) []llm.StreamEvent{
					func(llm.CompletionRequest) []llm.StreamEvent {
						return []llm.StreamEvent{
							{Type: llm.SEToolUseStart, ToolID: "w1", ToolName: "write_file"},
							{Type: llm.SEToolInputJSON, Text: `{"path":"api/README.md","content":"hello api fixed\n"}`},
							{Type: llm.SEMessageDelta, StopReason: "tool_use"},
							{Type: llm.SEMessageStop},
						}
					},
					func(llm.CompletionRequest) []llm.StreamEvent {
						return []llm.StreamEvent{
							{Type: llm.SEToolUseStart, ToolID: "c1", ToolName: "git_commit"},
							{Type: llm.SEToolInputJSON, Text: `{"repository":"api","message":"fix typo in README"}`},
							{Type: llm.SEMessageDelta, StopReason: "tool_use"},
							{Type: llm.SEMessageStop},
						}
					},
					func(llm.CompletionRequest) []llm.StreamEvent {
						return []llm.StreamEvent{
							{Type: llm.SEToolUseStart, ToolID: "p1", ToolName: "git_push"},
							{Type: llm.SEToolInputJSON, Text: `{"repository":"acme/api"}`},
							{Type: llm.SEMessageDelta, StopReason: "tool_use"},
							{Type: llm.SEMessageStop},
						}
					},
					func(llm.CompletionRequest) []llm.StreamEvent {
						return []llm.StreamEvent{
							{Type: llm.SETextDelta, Text: "Fixed and pushed. ghs_"},
							{Type: llm.SETextDelta, Text: "splitsecret98765 "},
							{Type: llm.SETextDelta, Text: tok[:10]},
							{Type: llm.SETextDelta, Text: tok[10:] + " done."},
							{Type: llm.SEMessageDelta, StopReason: "end_turn"},
							{Type: llm.SEMessageStop},
						}
					},
				},
			}

			nh := runtime.NewNormaHarness(cfg, nil).WithProviderFactory(func(runtime.Config, contracts.HarnessTask) (llm.Provider, error) {
				return sp, nil
			})
			srv, err := New(Options{Config: cfg, Harness: nh})
			if err != nil {
				t.Fatal(err)
			}

			payload := map[string]any{
				"threadId": "sess-e2e-" + name,
				"runId":    "run-e2e-" + name,
				"state":    map[string]any{},
				"tools":    []any{},
				"context":  []any{},
				"messages": []any{map[string]any{"id": "m1", "role": "user", "content": "fix typo and push"}},
				"forwardedProps": map[string]any{
					"sf_runtime": map[string]any{
						"org_id":            "org-1",
						"workspace_id":      "ws-1",
						"session_id":        "sess-e2e-" + name,
						"model":             "gpt-4o-mini",
						"gateway_base_url":  proxyBase + "/default",
						"session_token":     tok,
						"stateless_history": true,
						"a2ui":              map[string]any{"enabled": a2uiEnabled, "versions": []string{"1.0"}},
						"git": map[string]any{
							"version":        1,
							"proxy_base_url": proxyBase,
							"unknown_top":    "ignored",
							"repositories": []any{
								map[string]any{
									"id":             "repo_1",
									"connection_id":  "gitc_e2e",
									"host":           "github.com",
									"full_name":      "acme/api",
									"clone_url":      proxyBase + "/git-gitc_e2e/acme/api.git",
									"api_base_url":   proxyBase + "/gitapi-gitc_e2e",
									"default_branch": "main",
									"ref":            "main",
									"access":         "write",
									"checkout_dir":   "api",
									"extra_repo_key": true,
								},
								map[string]any{
									"id":             "repo_2",
									"connection_id":  "gitc_e2e",
									"host":           "github.com",
									"full_name":      "acme/docs",
									"clone_url":      proxyBase + "/git-gitc_e2e/acme/docs.git",
									"api_base_url":   proxyBase + "/gitapi-gitc_e2e",
									"default_branch": "main",
									"ref":            "main",
									"access":         "read",
									"checkout_dir":   "docs",
								},
							},
							"identity": map[string]any{
								"mode":        "app",
								"name":        "acme-sf[bot]",
								"email":       "123+acme-sf[bot]@users.noreply.github.com",
								"extra_ident": 42,
							},
						},
					},
				},
			}
			raw, _ := json.Marshal(payload)
			req := httptest.NewRequest(http.MethodPost, "/invocations", bytes.NewReader(raw))
			req.Header.Set("Authorization", "Bearer svc-tok")
			req.Header.Set("X-SF-Org-ID", "org-1")
			req.Header.Set("X-SF-Workspace-ID", "ws-1")
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			sse := rec.Body.String()
			if rec.Code != http.StatusOK || !strings.Contains(sse, `"type":"success"`) {
				t.Fatalf("SSE failed (%d):\n%s", rec.Code, sse)
			}
			if !strings.Contains(sse, `"toolCallName":"git_checkout"`) {
				t.Fatalf("missing git_checkout events in SSE:\n%s", sse)
			}

			// Verify prompt + registered tools on first model call.
			if len(sp.seen) == 0 {
				t.Fatal("model was not called")
			}
			sysPrompt := strings.Join(sp.seen[0].System, "\n")
			if !strings.Contains(sysPrompt, "Repositories checked out for this run:") ||
				!strings.Contains(sysPrompt, "- api/ — acme/api (github.com), branch main, default branch main, access: write") ||
				!strings.Contains(sysPrompt, "- docs/ — acme/docs (github.com), branch main, default branch main, access: read") {
				t.Errorf("unexpected system prompt:\n%s", sysPrompt)
			}
			toolNames := map[string]bool{}
			for _, td := range sp.seen[0].Tools {
				toolNames[td.Name] = true
			}
			for _, want := range []string{"git_status", "git_diff", "git_log", "git_fetch", "git_branch", "git_commit", "git_push"} {
				if !toolNames[want] {
					t.Errorf("missing expected tool %q", want)
				}
			}

			// Token scan across SSE and system prompt (including split-chunk streaming deltas).
			basicB64 := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok))
			for _, leak := range []string{tok, basicB64, "ghs_", "splitsecret98765"} {
				if strings.Contains(sse, leak) {
					t.Errorf("secret %q leaked into SSE events", leak)
				}
			}
			if !strings.Contains(sse, "[REDACTED]") {
				t.Errorf("expected [REDACTED] placeholder in SSE output")
			}
			if strings.Contains(sysPrompt, tok) || strings.Contains(sysPrompt, basicB64) {
				t.Error("session token leaked into system prompt")
			}

			// Verify run directory was cleaned up, while parent session dir remains.
			runDir := filepath.Join(wsRoot, "org-1", "sess-e2e-"+name, "run-e2e-"+name)
			if _, err := os.Stat(runDir); !os.IsNotExist(err) {
				t.Errorf("expected runDir %s to be deleted after completion", runDir)
			}
			sessDir := filepath.Join(wsRoot, "org-1", "sess-e2e-"+name)
			if _, err := os.Stat(sessDir); err != nil {
				t.Errorf("parent session dir %s should remain: %v", sessDir, err)
			}
		})
	}

	// Verify commit actually landed in bare repo with configured bot identity!
	logOut, err := exec.Command("git", "--git-dir="+filepath.Join(bareRoot, "acme", "api.git"), "log", "-1", "--format=%an <%ae> %s", "main").Output()
	if err != nil {
		t.Fatalf("inspect bare repo log: %v", err)
	}
	if !strings.Contains(string(logOut), "acme-sf[bot] <123+acme-sf[bot]@users.noreply.github.com> fix typo in README") {
		t.Fatalf("unexpected bare repo head commit: %q", string(logOut))
	}
}

func TestAGUI_ReadOnlyOnlyRegistersReadToolsAndCheckoutFailureEmitsRunError(t *testing.T) {
	bin := buildE2ENormaBin(t)
	tok := "e2e-ro-token-777"

	// 1. Read-only workspace -> only 4 read git_* tools registered.
	proxyOK, _ := newE2EGitProxy(t, "gitc_ro", tok, 0)
	proxyBase := proxyOK.URL + "/v1/connectors"

	cfg := newTestConfig(t)
	cfg.ServiceToken = "svc-tok"
	cfg.GitCredentialHelper = bin + " git-credential-helper"
	sp := &scriptedProvider{}
	nh := runtime.NewNormaHarness(cfg, nil).WithProviderFactory(func(runtime.Config, contracts.HarnessTask) (llm.Provider, error) {
		return sp, nil
	})
	srv, err := New(Options{Config: cfg, Harness: nh})
	if err != nil {
		t.Fatal(err)
	}
	body := `{
		"threadId":"s-ro","runId":"r-ro","state":{},"tools":[],"context":[],
		"messages":[{"id":"m1","role":"user","content":"inspect docs"}],
		"forwardedProps":{"sf_runtime":{
			"session_id":"s-ro","model":"m","gateway_base_url":"` + proxyBase + `/default",
			"session_token":"` + tok + `","stateless_history":true,
			"git":{"version":1,"proxy_base_url":"` + proxyBase + `",
				"repositories":[{"id":"r1","connection_id":"gitc_ro","host":"github.com","full_name":"acme/docs","clone_url":"` + proxyBase + `/git-gitc_ro/acme/docs.git","api_base_url":"` + proxyBase + `/gitapi-gitc_ro","default_branch":"main","ref":"main","access":"read","checkout_dir":"docs"}],
				"identity":{"mode":"app","name":"bot","email":"b@e.com"}}
		}}
	}`
	req := httptest.NewRequest(http.MethodPost, "/invocations", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer svc-tok")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("read-only run failed: %d %s", rec.Code, rec.Body.String())
	}
	toolNames := map[string]bool{}
	for _, td := range sp.seen[0].Tools {
		toolNames[td.Name] = true
	}
	for _, want := range []string{"git_status", "git_diff", "git_log", "git_fetch"} {
		if !toolNames[want] {
			t.Errorf("missing read tool %q", want)
		}
	}
	for _, forbid := range []string{"git_branch", "git_commit", "git_push"} {
		if toolNames[forbid] {
			t.Errorf("write tool %q must not be registered for read-only workspace", forbid)
		}
	}

	// 2. Checkout 403 -> RUN_ERROR with code=git_checkout_failed, zero model calls, zero token leaks.
	proxy403, _ := newE2EGitProxy(t, "gitc_403", tok, http.StatusForbidden)
	p403Base := proxy403.URL + "/v1/connectors"
	spFail := &scriptedProvider{}
	nhFail := runtime.NewNormaHarness(cfg, nil).WithProviderFactory(func(runtime.Config, contracts.HarnessTask) (llm.Provider, error) {
		return spFail, nil
	})
	srvFail, err := New(Options{Config: cfg, Harness: nhFail})
	if err != nil {
		t.Fatal(err)
	}
	body403 := `{
		"threadId":"s-403","runId":"r-403","state":{},"tools":[],"context":[],
		"messages":[{"id":"m1","role":"user","content":"inspect docs"}],
		"forwardedProps":{"sf_runtime":{
			"session_id":"s-403","model":"m","gateway_base_url":"` + p403Base + `/default",
			"session_token":"` + tok + `","stateless_history":true,
			"git":{"version":1,"proxy_base_url":"` + p403Base + `",
				"repositories":[{"id":"r1","connection_id":"gitc_403","host":"github.com","full_name":"acme/docs","clone_url":"` + p403Base + `/git-gitc_403/acme/docs.git","api_base_url":"` + p403Base + `/gitapi-gitc_403","default_branch":"main","ref":"main","access":"read","checkout_dir":"docs"}],
				"identity":{"mode":"app","name":"bot","email":"b@e.com"}}
		}}
	}`
	req = httptest.NewRequest(http.MethodPost, "/invocations", bytes.NewBufferString(body403))
	req.Header.Set("Authorization", "Bearer svc-tok")
	rec = httptest.NewRecorder()
	srvFail.Handler().ServeHTTP(rec, req)
	sse := rec.Body.String()
	if !strings.Contains(sse, `"type":"RUN_ERROR"`) || !strings.Contains(sse, `"code":"git_checkout_failed"`) || !strings.Contains(sse, "access denied by the gateway") {
		t.Fatalf("expected git_checkout_failed RUN_ERROR, got:\n%s", sse)
	}
	if len(spFail.seen) != 0 {
		t.Errorf("model should not be called when git checkout fails")
	}
	if strings.Contains(sse, tok) {
		t.Errorf("session token leaked in failed checkout SSE")
	}
}
