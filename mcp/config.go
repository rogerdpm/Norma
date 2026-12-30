package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

var envPlaceholderRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// ServerConfig configures one MCP server loaded from TOML/JSON (matching agent_harnesses mcp_client/config.py).
type ServerConfig struct {
	Transport             string            `toml:"transport" json:"transport"`
	Enabled               *bool             `toml:"enabled" json:"enabled"`
	ToolPrefix            string            `toml:"tool_prefix" json:"tool_prefix"`
	AllowedTools          []string          `toml:"allowed_tools" json:"allowed_tools"`
	BlockedTools          []string          `toml:"blocked_tools" json:"blocked_tools"`
	ApprovalRequiredTools []string          `toml:"approval_required_tools" json:"approval_required_tools"`
	Command               string            `toml:"command" json:"command"`
	Args                  []string          `toml:"args" json:"args"`
	Env                   map[string]string `toml:"env" json:"env"`
	Cwd                   string            `toml:"cwd" json:"cwd"`
	URL                   string            `toml:"url" json:"url"`
	Headers               map[string]string `toml:"headers" json:"headers"`
	TimeoutSeconds        float64           `toml:"timeout_seconds" json:"timeout_seconds"`
	StreamReadTimeoutSecs float64           `toml:"stream_read_timeout_seconds" json:"stream_read_timeout_seconds"`
	Audience              string            `toml:"audience" json:"audience"`
	TokenProvider         TokenProvider     `toml:"-" json:"-"`
	envProvenance         map[string]string
	headersProvenance     map[string]string
	urlProvenance         string
}

// IsEnabled reports whether this server config is enabled (defaults to true).
func (s ServerConfig) IsEnabled() bool {
	return s.Enabled == nil || *s.Enabled
}

// Timeout returns the configured RPC timeout (default 30s).
func (s ServerConfig) Timeout() time.Duration {
	if s.TimeoutSeconds <= 0 {
		return 30 * time.Second
	}
	return time.Duration(s.TimeoutSeconds * float64(time.Second))
}

// StreamReadTimeout returns the configured stream read timeout (default 300s).
func (s ServerConfig) StreamReadTimeout() time.Duration {
	if s.StreamReadTimeoutSecs <= 0 {
		return 300 * time.Second
	}
	return time.Duration(s.StreamReadTimeoutSecs * float64(time.Second))
}

// LoadConfigFile parses a TOML or JSON MCP configuration file (supporting either
// [mcp_servers.<name>] or top-level <name> tables) and expands ${VAR} placeholders
// for enabled servers.
func LoadConfigFile(path string) (map[string]ServerConfig, error) {
	clean := filepath.Clean(path)
	// #nosec G304 -- LoadConfigFile reads the operator-configured HARNESS_MCP_CONFIG_PATH.
	raw, err := os.ReadFile(clean)
	if err != nil {
		return nil, fmt.Errorf("mcp config: read %q: %w", clean, err)
	}
	if strings.EqualFold(filepath.Ext(clean), ".json") {
		var top map[string]json.RawMessage
		if err := json.Unmarshal(raw, &top); err != nil {
			return nil, fmt.Errorf("mcp config: parse JSON: %w", err)
		}
		if nested, ok := top["mcp_servers"]; ok {
			var servers map[string]ServerConfig
			if err := json.Unmarshal(nested, &servers); err != nil {
				return nil, fmt.Errorf("mcp config: parse mcp_servers: %w", err)
			}
			return NormalizeServers(servers)
		}
		var servers map[string]ServerConfig
		if err := json.Unmarshal(raw, &servers); err != nil {
			return nil, fmt.Errorf("mcp config: parse JSON servers: %w", err)
		}
		return NormalizeServers(servers)
	}

	var wrapper struct {
		MCPServers map[string]ServerConfig `toml:"mcp_servers"`
	}
	md, err := toml.Decode(string(raw), &wrapper)
	if err != nil {
		return nil, fmt.Errorf("mcp config: parse TOML: %w", err)
	}
	if len(wrapper.MCPServers) > 0 {
		return NormalizeServers(wrapper.MCPServers)
	}
	if len(md.Undecoded()) > 0 {
		var top map[string]ServerConfig
		if _, err := toml.Decode(string(raw), &top); err != nil {
			return nil, fmt.Errorf("mcp config: parse TOML servers: %w", err)
		}
		return NormalizeServers(top)
	}
	return map[string]ServerConfig{}, nil
}

// NormalizeServers infers transports, expands ${VAR} references on enabled servers,
// and validates every server entry without leaking secret values in errors.
func NormalizeServers(in map[string]ServerConfig) (map[string]ServerConfig, error) {
	out := make(map[string]ServerConfig, len(in))
	for name, cfg := range in {
		if strings.TrimSpace(name) == "" {
			return nil, errors.New("mcp config: server name must not be empty")
		}
		if cfg.ToolPrefix == "" {
			cfg.ToolPrefix = name
		}
		hasCmd := strings.TrimSpace(cfg.Command) != ""
		hasURL := strings.TrimSpace(cfg.URL) != ""
		if cfg.Transport == "" {
			switch {
			case hasCmd && !hasURL:
				cfg.Transport = "stdio"
			case hasURL && !hasCmd:
				cfg.Transport = "streamable_http"
			default:
				return nil, fmt.Errorf("mcp config %q: must set either command (stdio) or url (streamable_http)", name)
			}
		}
		switch cfg.Transport {
		case "stdio":
			if !hasCmd {
				return nil, fmt.Errorf("mcp config %q: stdio transport requires command", name)
			}
		case "streamable_http":
			if !hasURL {
				return nil, fmt.Errorf("mcp config %q: streamable_http transport requires url", name)
			}
		default:
			return nil, fmt.Errorf("mcp config %q: unsupported transport %q (want stdio or streamable_http)", name, cfg.Transport)
		}

		if cfg.IsEnabled() {
			if len(cfg.Env) > 0 {
				cfg.envProvenance = make(map[string]string, len(cfg.Env))
				expanded := make(map[string]string, len(cfg.Env))
				for k, v := range cfg.Env {
					cfg.envProvenance[k] = v
					ev, err := expandEnvVars(v)
					if err != nil {
						return nil, fmt.Errorf("mcp config %q: env.%s: %w", name, k, err)
					}
					expanded[k] = ev
				}
				cfg.Env = expanded
			}
			if len(cfg.Headers) > 0 {
				cfg.headersProvenance = make(map[string]string, len(cfg.Headers))
				expanded := make(map[string]string, len(cfg.Headers))
				for k, v := range cfg.Headers {
					cfg.headersProvenance[k] = v
					ev, err := expandEnvVars(v)
					if err != nil {
						return nil, fmt.Errorf("mcp config %q: headers.%s: %w", name, k, err)
					}
					expanded[k] = ev
				}
				cfg.Headers = expanded
			}
			if cfg.Transport == "streamable_http" {
				cfg.urlProvenance = cfg.URL
				eu, err := expandEnvVars(cfg.URL)
				if err != nil {
					return nil, fmt.Errorf("mcp config %q: url: %w", name, err)
				}
				if _, err := ValidateHTTPURL(eu); err != nil {
					return nil, fmt.Errorf("mcp config %q: %w", name, err)
				}
				cfg.URL = eu
			}
		}
		out[name] = cfg
	}
	return out, nil
}

func expandEnvVars(s string) (string, error) {
	var missing []string
	res := envPlaceholderRe.ReplaceAllStringFunc(s, func(match string) string {
		sub := envPlaceholderRe.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		val, ok := os.LookupEnv(sub[1])
		if !ok {
			missing = append(missing, sub[1])
			return match
		}
		return val
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("missing environment variable(s): %s", strings.Join(missing, ", "))
	}
	return res, nil
}
