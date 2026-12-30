package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

const maxHTTPRPCBytes = 8 << 20 // 8 MiB

var forbiddenQueryParams = map[string]bool{
	"access_token":  true,
	"api_key":       true,
	"apikey":        true,
	"authorization": true,
	"secret":        true,
	"token":         true,
}

// TokenProvider supplies outbound Bearer tokens for Streamable HTTP MCP servers.
type TokenProvider interface {
	GetToken(ctx context.Context, audience string) (string, error)
}

// ValidateHTTPURL enforces the agent_harnesses MCP HTTP URL policy:
// http(s) scheme, non-empty host, no embedded userinfo, and no credential query params.
func ValidateHTTPURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, errors.New("mcp: invalid HTTP URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return nil, errors.New("mcp: URL must use http or https with a host")
	}
	if u.User != nil {
		return nil, errors.New("mcp: URL must not contain embedded userinfo credentials")
	}
	for k := range u.Query() {
		if forbiddenQueryParams[strings.ToLower(k)] {
			return nil, fmt.Errorf("mcp: URL query parameter %q must not carry credentials", k)
		}
	}
	return u, nil
}

// StreamableHTTPOptions configures a Streamable HTTP MCP client.
type StreamableHTTPOptions struct {
	URL               string
	Headers           map[string]string
	Timeout           time.Duration
	StreamReadTimeout time.Duration
	TokenProvider     TokenProvider
	Audience          string
	HTTPClient        *http.Client
}

// StreamableHTTPClient speaks MCP JSON-RPC 2.0 over Streamable HTTP (POST JSON,
// accepting either application/json or text/event-stream responses).
type StreamableHTTPClient struct {
	server        string
	endpoint      string
	headers       map[string]string
	tokenProvider TokenProvider
	audience      string
	httpClient    *http.Client
	nextID        atomic.Int64

	mu        sync.RWMutex
	sessionID string
}

// NewStreamableHTTPClient validates opts, performs the MCP initialize handshake,
// and returns a ready StreamableHTTPClient.
func NewStreamableHTTPClient(ctx context.Context, server string, opts StreamableHTTPOptions) (*StreamableHTTPClient, error) {
	u, err := ValidateHTTPURL(opts.URL)
	if err != nil {
		return nil, err
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: timeout}
	}
	hdrs := make(map[string]string, len(opts.Headers))
	maps.Copy(hdrs, opts.Headers)
	c := &StreamableHTTPClient{
		server:        server,
		endpoint:      u.String(),
		headers:       hdrs,
		tokenProvider: opts.TokenProvider,
		audience:      opts.Audience,
		httpClient:    hc,
	}
	if err := c.initialize(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

// Close releases resources (no persistent socket to tear down).
func (c *StreamableHTTPClient) Close() error { return nil }

func (c *StreamableHTTPClient) initialize(ctx context.Context) error {
	_, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "norma", "version": "0.3"},
	})
	if err != nil {
		return err
	}
	return c.notify(ctx, "notifications/initialized", map[string]any{})
}

func (c *StreamableHTTPClient) notify(ctx context.Context, method string, params any) error {
	body, err := json.Marshal(rpcRequest{JSONRPC: "2.0", Method: method, Params: params})
	if err != nil {
		return err
	}
	resp, err := c.doPost(ctx, body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("mcp http notify %s: HTTP %d", method, resp.StatusCode)
	}
	return nil
}

func (c *StreamableHTTPClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := int(c.nextID.Add(1))
	body, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	if err != nil {
		return nil, err
	}
	resp, err := c.doPost(ctx, body)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if sid := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); sid != "" {
		c.mu.Lock()
		c.sessionID = sid
		c.mu.Unlock()
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("mcp http %s: HTTP %d", method, resp.StatusCode)
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		return parseSSERPCResponse(resp.Body, id)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPRPCBytes))
	if err != nil {
		return nil, err
	}
	var rpcResp rpcResponse
	if err := json.Unmarshal(raw, &rpcResp); err != nil {
		return nil, fmt.Errorf("mcp http: invalid JSON-RPC response: %w", err)
	}
	if rpcResp.Error != nil {
		return nil, rpcResp.Error
	}
	return rpcResp.Result, nil
}

func (c *StreamableHTTPClient) doPost(ctx context.Context, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	c.mu.RLock()
	sid := c.sessionID
	c.mu.RUnlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	if c.tokenProvider != nil {
		tok, err := c.tokenProvider.GetToken(ctx, c.audience)
		if err != nil {
			return nil, fmt.Errorf("mcp http: token provider: %w", err)
		}
		if strings.TrimSpace(tok) != "" {
			req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(tok))
		}
	}
	return c.httpClient.Do(req)
}

func parseSSERPCResponse(r io.Reader, expectedID int) (json.RawMessage, error) {
	sc := bufio.NewScanner(io.LimitReader(r, maxHTTPRPCBytes))
	sc.Buffer(make([]byte, 0, 64*1024), maxHTTPRPCBytes)
	var dataLines []string
	var lastResp *rpcResponse
	flush := func() (json.RawMessage, bool, error) {
		if len(dataLines) == 0 {
			return nil, false, nil
		}
		payload := strings.Join(dataLines, "\n")
		dataLines = nil
		var resp rpcResponse
		if err := json.Unmarshal([]byte(payload), &resp); err != nil {
			return nil, false, nil
		}
		if resp.ID == expectedID {
			if resp.Error != nil {
				return nil, true, resp.Error
			}
			return resp.Result, true, nil
		}
		if resp.ID != 0 {
			cp := resp
			lastResp = &cp
		}
		return nil, false, nil
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if res, ok, err := flush(); ok {
				return res, err
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if res, ok, err := flush(); ok {
		return res, err
	}
	if lastResp != nil {
		if lastResp.Error != nil {
			return nil, lastResp.Error
		}
		return lastResp.Result, nil
	}
	return nil, errors.New("mcp http: SSE stream ended without JSON-RPC response")
}

// ListRemoteTools discovers all tools across nextCursor pages.
func (c *StreamableHTTPClient) ListRemoteTools(ctx context.Context) ([]remoteTool, error) {
	var all []remoteTool
	cursor := ""
	for range 50 {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := c.call(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var res struct {
			Tools      []remoteTool `json:"tools"`
			NextCursor string       `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return nil, err
		}
		all = append(all, res.Tools...)
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	return all, nil
}

// CallTool invokes a named remote tool over Streamable HTTP.
func (c *StreamableHTTPClient) CallTool(ctx context.Context, name string, args any) (string, bool, error) {
	raw, err := c.call(ctx, "tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return "", false, err
	}
	var res struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", false, fmt.Errorf("bad MCP response: %w", err)
	}
	var b strings.Builder
	for _, blk := range res.Content {
		b.WriteString(blk.Text)
	}
	return b.String(), res.IsError, nil
}

// Tools adapts all discovered remote tools to Norma CoreTools.
func (c *StreamableHTTPClient) Tools(ctx context.Context) ([]tool.CoreTool, error) {
	rts, err := c.ListRemoteTools(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]tool.CoreTool, 0, len(rts))
	for _, rt := range rts {
		rt := rt
		schema := rt.InputSchema
		if schema == nil {
			schema = map[string]any{"type": "object"}
		}
		full := ToolName(c.server, rt.Name)
		out = append(out, tool.Build(tool.Spec{
			Name:        full,
			Description: rt.Description,
			Schema:      schema,
			Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
				return permission.AskUser("call MCP tool " + full + "?")
			},
			Run: func(ctx context.Context, in json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
				var args any
				if len(in) > 0 {
					_ = json.Unmarshal(in, &args)
				}
				text, isErr, err := c.CallTool(ctx, rt.Name, args)
				if err != nil {
					return tool.Errorf("Error: " + err.Error()), nil
				}
				return tool.Result{Content: []llm.ContentBlock{llm.TextBlock(tool.Capture(tc, text))}, IsError: isErr}, nil
			},
		}))
	}
	return out, nil
}
