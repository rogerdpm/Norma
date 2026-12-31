package gitops_test

import (
	"bytes"
	"encoding/base64"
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
	"time"
)

type recordedGitRequest struct {
	Method      string
	Path        string
	Query       string
	AuthHeader  string
	Token       string
	ReceivePack bool
}

type stubGitProxy struct {
	t            *testing.T
	server       *httptest.Server
	projectRoot  string
	connectionID string

	mu            sync.Mutex
	validTokens   map[string]bool
	readOnlyRepos map[string]bool // e.g. "acme/docs"
	injectStatus  map[string][]int
	delayPerRepo  map[string]time.Duration
	requests      []recordedGitRequest
}

func newStubGitProxy(t *testing.T, connectionID string, tokens ...string) *stubGitProxy {
	t.Helper()
	root := t.TempDir()
	valid := make(map[string]bool, len(tokens))
	for _, tok := range tokens {
		valid[tok] = true
	}
	p := &stubGitProxy{
		t:             t,
		projectRoot:   root,
		connectionID:  connectionID,
		validTokens:   valid,
		readOnlyRepos: map[string]bool{},
		injectStatus:  map[string][]int{},
		delayPerRepo:  map[string]time.Duration{},
	}

	execPathOut, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Fatalf("git --exec-path: %v", err)
	}
	backendBin := filepath.Join(strings.TrimSpace(string(execPathOut)), "git-http-backend")
	if _, err := os.Stat(backendBin); err != nil {
		t.Fatalf("git-http-backend not found at %s: %v", backendBin, err)
	}

	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.handle(w, r, backendBin)
	}))
	t.Cleanup(p.server.Close)
	return p
}

func (p *stubGitProxy) proxyBaseURL() string {
	return p.server.URL + "/v1/connectors"
}

func (p *stubGitProxy) cloneURL(fullName string) string {
	return p.proxyBaseURL() + "/git-" + p.connectionID + "/" + fullName + ".git"
}

func (p *stubGitProxy) createRepo(fullName string, readOnly bool, branches map[string]map[string]string) string {
	p.t.Helper()
	bareDir := filepath.Join(p.projectRoot, filepath.FromSlash(fullName)+".git")
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		p.t.Fatal(err)
	}
	runBareGit(p.t, bareDir, "init", "--bare")
	runBareGit(p.t, bareDir, "config", "http.receivepack", "true")
	runBareGit(p.t, bareDir, "symbolic-ref", "HEAD", "refs/heads/main")

	if readOnly {
		p.mu.Lock()
		p.readOnlyRepos[fullName] = true
		p.mu.Unlock()
	}

	if len(branches) == 0 {
		return bareDir
	}

	work := p.t.TempDir()
	runBareGit(p.t, work, "init")
	runBareGit(p.t, work, "config", "user.name", "Seed Bot")
	runBareGit(p.t, work, "config", "user.email", "seed@example.com")
	runBareGit(p.t, work, "remote", "add", "origin", bareDir)

	// Always seed main first if present.
	first := true
	seedBranch := func(br string, files map[string]string) {
		if first {
			runBareGit(p.t, work, "checkout", "-B", br)
			first = false
		} else {
			runBareGit(p.t, work, "checkout", "-B", br)
		}
		for rel, content := range files {
			full := filepath.Join(work, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				p.t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				p.t.Fatal(err)
			}
		}
		runBareGit(p.t, work, "add", "-A")
		runBareGit(p.t, work, "commit", "-m", "seed "+br)
		runBareGit(p.t, work, "push", "origin", br)
	}
	if mainFiles, ok := branches["main"]; ok {
		seedBranch("main", mainFiles)
	}
	for br, files := range branches {
		if br == "main" {
			continue
		}
		seedBranch(br, files)
	}
	return bareDir
}

func (p *stubGitProxy) pushExternalCommit(fullName, branch, filename, content string) {
	p.t.Helper()
	bareDir := filepath.Join(p.projectRoot, filepath.FromSlash(fullName)+".git")
	work := p.t.TempDir()
	runBareGit(p.t, work, "clone", "--branch", branch, bareDir, ".")
	runBareGit(p.t, work, "config", "user.name", "Other User")
	runBareGit(p.t, work, "config", "user.email", "other@example.com")
	if err := os.WriteFile(filepath.Join(work, filename), []byte(content), 0o644); err != nil {
		p.t.Fatal(err)
	}
	runBareGit(p.t, work, "add", "-A")
	runBareGit(p.t, work, "commit", "-m", "external commit")
	runBareGit(p.t, work, "push", "origin", branch)
}

func (p *stubGitProxy) setStatus(fullName string, codes ...int) {
	p.mu.Lock()
	p.injectStatus[fullName] = append([]int(nil), codes...)
	p.mu.Unlock()
}

func (p *stubGitProxy) setDelay(fullName string, d time.Duration) {
	p.mu.Lock()
	p.delayPerRepo[fullName] = d
	p.mu.Unlock()
}

func (p *stubGitProxy) recorded() []recordedGitRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	cp := make([]recordedGitRequest, len(p.requests))
	copy(cp, p.requests)
	return cp
}

func (p *stubGitProxy) handle(w http.ResponseWriter, r *http.Request, backendBin string) {
	prefix := "/v1/connectors/git-" + p.connectionID + "/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		http.NotFound(w, r)
		return
	}
	gitPath := "/" + strings.TrimPrefix(r.URL.Path, prefix)
	repoName := extractRepoName(gitPath)
	isReceivePack := strings.Contains(r.URL.RawQuery, "service=git-receive-pack") || strings.HasSuffix(gitPath, "/git-receive-pack")

	authHdr := r.Header.Get("Authorization")
	tok, authOK := p.checkBasicAuth(authHdr)

	p.mu.Lock()
	p.requests = append(p.requests, recordedGitRequest{
		Method:      r.Method,
		Path:        r.URL.Path,
		Query:       r.URL.RawQuery,
		AuthHeader:  authHdr,
		Token:       tok,
		ReceivePack: isReceivePack,
	})
	delay := p.delayPerRepo[repoName]
	var injected int
	if q := p.injectStatus[repoName]; len(q) > 0 {
		injected = q[0]
		if len(q) > 1 {
			p.injectStatus[repoName] = q[1:]
		} else if injected == http.StatusBadGateway || injected == http.StatusServiceUnavailable || injected == http.StatusGatewayTimeout {
			// Pop transient error once so retry succeeds unless multiple were queued.
			delete(p.injectStatus, repoName)
		}
	}
	readOnly := p.readOnlyRepos[repoName]
	p.mu.Unlock()

	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}

	if !authOK {
		w.Header().Set("WWW-Authenticate", `Basic realm="stub"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	if injected != 0 {
		if injected == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", `Basic realm="stub"`)
		}
		http.Error(w, http.StatusText(injected), injected)
		return
	}

	if isReceivePack && readOnly {
		http.Error(w, "Forbidden: repository is read-only", http.StatusForbidden)
		return
	}

	// Buffer body so CGI always receives Content-Length (handles chunked bodies cleanly).
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	r2 := r.Clone(r.Context())
	r2.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	r2.ContentLength = int64(len(bodyBytes))
	r2.TransferEncoding = nil
	r2.URL.Path = gitPath

	handler := &cgi.Handler{
		Path: backendBin,
		Env: []string{
			"GIT_PROJECT_ROOT=" + p.projectRoot,
			"GIT_HTTP_EXPORT_ALL=1",
			"PATH_INFO=" + gitPath,
			"REMOTE_USER=stub",
			"REMOTE_ADDR=127.0.0.1",
		},
	}
	handler.ServeHTTP(w, r2)
}

func (p *stubGitProxy) checkBasicAuth(hdr string) (string, bool) {
	if !strings.HasPrefix(hdr, "Basic ") {
		return "", false
	}
	dec, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(hdr, "Basic "))
	if err != nil {
		return "", false
	}
	user, pass, ok := strings.Cut(string(dec), ":")
	if !ok || user != "x-access-token" {
		return "", false
	}
	p.mu.Lock()
	valid := p.validTokens[pass]
	p.mu.Unlock()
	return pass, valid
}

func extractRepoName(gitPath string) string {
	trimmed := strings.TrimPrefix(gitPath, "/")
	idx := strings.Index(trimmed, ".git")
	if idx < 0 {
		return trimmed
	}
	return trimmed[:idx]
}

func runBareGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return string(out)
}
