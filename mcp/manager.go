package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"sync"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// ServerStatus reports the live connection state of one managed MCP server.
type ServerStatus struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	State   string `json:"state"` // pending | connected | failed | disabled
	Error   string `json:"error,omitempty"`
}

type managedTool struct {
	serverName       string
	remoteName       string
	namespacedName   string
	description      string
	schema           map[string]any
	requiresApproval bool
}

type managedServer struct {
	cfg    ServerConfig
	stdio  *Client
	http   *StreamableHTTPClient
	status ServerStatus
}

// Manager orchestrates multiple configured stdio and Streamable HTTP MCP servers,
// handling allow/block/approval tool filtering, namespacing, and status tracking.
type Manager struct {
	mu      sync.RWMutex
	configs map[string]ServerConfig
	servers map[string]*managedServer
	tools   map[string]managedTool
}

// NewManager creates an MCP Manager for the given normalized server configs.
func NewManager(configs map[string]ServerConfig) (*Manager, error) {
	norm, err := NormalizeServers(configs)
	if err != nil {
		return nil, err
	}
	m := &Manager{
		configs: norm,
		servers: make(map[string]*managedServer, len(norm)),
		tools:   make(map[string]managedTool),
	}
	for name, cfg := range norm {
		state := "pending"
		if !cfg.IsEnabled() {
			state = "disabled"
		}
		m.servers[name] = &managedServer{
			cfg: cfg,
			status: ServerStatus{
				Name:    name,
				Enabled: cfg.IsEnabled(),
				State:   state,
			},
		}
	}
	return m, nil
}

// NewManagerFromFile loads a TOML/JSON MCP config file and constructs a Manager.
func NewManagerFromFile(path string) (*Manager, error) {
	cfgs, err := LoadConfigFile(path)
	if err != nil {
		return nil, err
	}
	return NewManager(cfgs)
}

// Start connects all enabled MCP servers and discovers their tools.
// If failFast is true, any connection or duplicate-tool error aborts and closes all sessions.
func (m *Manager) Start(ctx context.Context, failFast bool) error {
	names := make([]string, 0, len(m.configs))
	for name := range m.configs {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		cfg := m.configs[name]
		if !cfg.IsEnabled() {
			continue
		}
		if err := m.connectServer(ctx, name, cfg); err != nil {
			m.mu.Lock()
			m.servers[name].status.State = "failed"
			m.servers[name].status.Error = err.Error()
			m.mu.Unlock()
			if failFast {
				_ = m.Close()
				return fmt.Errorf("mcp manager: server %q: %w", name, err)
			}
		}
	}
	return nil
}

func (m *Manager) connectServer(ctx context.Context, name string, cfg ServerConfig) error {
	cctx, cancel := context.WithTimeout(ctx, cfg.Timeout())
	defer cancel()

	ms := m.servers[name]
	var discovered []remoteTool
	switch cfg.Transport {
	case "stdio":
		client, err := NewStdioClient(cctx, name, cfg.Command, cfg.Env, cfg.Args...)
		if err != nil {
			return err
		}
		raw, err := client.conn.call(cctx, "tools/list", map[string]any{})
		if err != nil {
			_ = client.Close()
			return err
		}
		var res struct {
			Tools []remoteTool `json:"tools"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			_ = client.Close()
			return err
		}
		ms.stdio = client
		discovered = res.Tools
	case "streamable_http":
		client, err := NewStreamableHTTPClient(cctx, name, StreamableHTTPOptions{
			URL:               cfg.URL,
			Headers:           cfg.Headers,
			Timeout:           cfg.Timeout(),
			StreamReadTimeout: cfg.StreamReadTimeout(),
			TokenProvider:     cfg.TokenProvider,
			Audience:          cfg.Audience,
		})
		if err != nil {
			return err
		}
		rts, err := client.ListRemoteTools(cctx)
		if err != nil {
			_ = client.Close()
			return err
		}
		ms.http = client
		discovered = rts
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, rt := range discovered {
		if len(cfg.AllowedTools) > 0 && !slices.Contains(cfg.AllowedTools, rt.Name) {
			continue
		}
		if slices.Contains(cfg.BlockedTools, rt.Name) {
			continue
		}
		ns := cfg.ToolPrefix + "__" + rt.Name
		if _, dup := m.tools[ns]; dup {
			return fmt.Errorf("duplicate MCP tool name %q", ns)
		}
		schema := rt.InputSchema
		if schema == nil {
			schema = map[string]any{"type": "object"}
		}
		m.tools[ns] = managedTool{
			serverName:       name,
			remoteName:       rt.Name,
			namespacedName:   ns,
			description:      rt.Description,
			schema:           schema,
			requiresApproval: slices.Contains(cfg.ApprovalRequiredTools, rt.Name) || slices.Contains(cfg.ApprovalRequiredTools, ns),
		}
	}
	ms.status.State = "connected"
	ms.status.Error = ""
	return nil
}

// Close shuts down all active MCP server connections.
func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ms := range m.servers {
		if ms.stdio != nil {
			_ = ms.stdio.Close()
			ms.stdio = nil
		}
		if ms.http != nil {
			_ = ms.http.Close()
			ms.http = nil
		}
	}
	return nil
}

// ServerStatuses returns sorted connection statuses for all configured servers.
func (m *Manager) ServerStatuses() []ServerStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ServerStatus, 0, len(m.servers))
	for _, ms := range m.servers {
		out = append(out, ms.status)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// RequiresApproval reports whether a namespaced MCP tool requires human approval.
func (m *Manager) RequiresApproval(namespacedName string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	mt, ok := m.tools[namespacedName]
	return ok && mt.requiresApproval
}

// CallTool invokes a managed namespaced MCP tool.
func (m *Manager) CallTool(ctx context.Context, namespacedName string, args any) (string, bool, error) {
	m.mu.RLock()
	mt, ok := m.tools[namespacedName]
	var ms *managedServer
	if ok {
		ms = m.servers[mt.serverName]
	}
	m.mu.RUnlock()
	if !ok || ms == nil {
		return "", false, fmt.Errorf("mcp manager: unknown tool %q", namespacedName)
	}
	cctx, cancel := context.WithTimeout(ctx, ms.cfg.Timeout())
	defer cancel()

	if ms.http != nil {
		return ms.http.CallTool(cctx, mt.remoteName, args)
	}
	if ms.stdio != nil {
		raw, err := ms.stdio.conn.call(cctx, "tools/call", map[string]any{"name": mt.remoteName, "arguments": args})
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
			return "", false, err
		}
		var out string
		for _, blk := range res.Content {
			out += blk.Text
		}
		return out, res.IsError, nil
	}
	return "", false, fmt.Errorf("mcp manager: server %q is not connected", mt.serverName)
}

// CoreTools adapts all filtered managed MCP tools into Norma tool.CoreTools.
func (m *Manager) CoreTools() []tool.CoreTool {
	m.mu.RLock()
	names := make([]string, 0, len(m.tools))
	for k := range m.tools {
		names = append(names, k)
	}
	sort.Strings(names)
	items := make([]managedTool, 0, len(names))
	for _, k := range names {
		items = append(items, m.tools[k])
	}
	m.mu.RUnlock()

	out := make([]tool.CoreTool, 0, len(items))
	for _, mt := range items {
		mt := mt
		out = append(out, tool.Build(tool.Spec{
			Name:        mt.namespacedName,
			Description: mt.description,
			Schema:      mt.schema,
			Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
				if mt.requiresApproval {
					return permission.AskUser("call MCP tool " + mt.namespacedName)
				}
				return permission.Allowed()
			},
			Run: func(ctx context.Context, in json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
				var args any
				if len(in) > 0 {
					_ = json.Unmarshal(in, &args)
				}
				text, isErr, err := m.CallTool(ctx, mt.namespacedName, args)
				if err != nil {
					return tool.Errorf("Error: " + err.Error()), nil
				}
				return tool.Result{Content: []llm.ContentBlock{llm.TextBlock(tool.Capture(tc, text))}, IsError: isErr}, nil
			},
		}))
	}
	return out
}
