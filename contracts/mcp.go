package contracts

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// Runtime MCP contract v1 constants.
const (
	MCPContractVersion     = 1
	MaxMCPServersPerRun    = 16
	MaxMCPNameLength       = 64
	MaxMCPDisplayNameLen   = 128
	MaxMCPDescriptionLen   = 1024
	MCPTransportStreamHTTP = "streamable-http"
)

var (
	mcpServerIDRe = regexp.MustCompile(`^mcp_[0-9a-hjkmnp-tv-z]{26}$`)
	mcpHandleRe   = regexp.MustCompile(`^mcph_[0-9a-hjkmnp-tv-z]{26}$`)
	mcpNameRe     = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
)

// MCPConfigError marks a validation error in forwardedProps.sf_runtime.mcp
// so the AG-UI layer emits RUN_ERROR with code "mcp_config_invalid".
type MCPConfigError struct {
	Reason string
}

func (e *MCPConfigError) Error() string {
	return "mcp_config_invalid: " + e.Reason
}

func mcpInvalid(reason string) error {
	return &MCPConfigError{Reason: reason}
}

// SFMCPServer describes one runtime MCP server grant under sf_runtime.mcp.servers.
type SFMCPServer struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	DisplayName  string    `json:"display_name"`
	Description  *string   `json:"description"`
	URL          string    `json:"url"`
	Transport    string    `json:"transport"`
	ToolPrefix   string    `json:"tool_prefix,omitempty"`
	AllowedTools *[]string `json:"allowed_tools,omitempty"`
	DeniedTools  *[]string `json:"denied_tools,omitempty"`
}

// EffectiveToolPrefix returns ToolPrefix if set, otherwise Name.
func (s SFMCPServer) EffectiveToolPrefix() string {
	if s.ToolPrefix != "" {
		return s.ToolPrefix
	}
	return s.Name
}

// DescriptionText returns the server description string (empty if nil).
func (s SFMCPServer) DescriptionText() string {
	if s.Description == nil {
		return ""
	}
	return *s.Description
}

// SFMCPConfig is the forwardedProps.sf_runtime.mcp payload (contract version 1).
type SFMCPConfig struct {
	Version      *int          `json:"version"`
	ProxyBaseURL string        `json:"proxy_base_url"`
	Servers      []SFMCPServer `json:"servers"`
}

// HasServers reports whether this run includes at least one runtime MCP server.
func (m *SFMCPConfig) HasServers() bool {
	return m != nil && len(m.Servers) > 0
}

// Validate enforces all Runtime MCP contract v1 validation rules (§3.3–§3.5)
// without echoing secrets or handles.
func (m *SFMCPConfig) Validate() error {
	if m == nil {
		return nil
	}
	if m.Version == nil || *m.Version != MCPContractVersion {
		return mcpInvalid(fmt.Sprintf("sf_runtime.mcp.version must be %d", MCPContractVersion))
	}
	proxyURL, err := validateCleanHTTPURL(m.ProxyBaseURL, "sf_runtime.mcp.proxy_base_url")
	if err != nil {
		return mcpInvalid(err.Error())
	}
	if !strings.HasSuffix(proxyURL.Path, "/mcp") {
		return mcpInvalid("sf_runtime.mcp.proxy_base_url path must end in '/mcp'")
	}
	if m.Servers == nil {
		return mcpInvalid("sf_runtime.mcp.servers must be an array")
	}
	if len(m.Servers) > MaxMCPServersPerRun {
		return mcpInvalid(fmt.Sprintf("sf_runtime.mcp.servers exceeds maximum of %d servers per run", MaxMCPServersPerRun))
	}

	baseOrigin := normalizedOrigin(proxyURL)
	baseSegments := strings.Split(proxyURL.Path, "/")
	seenNames := make(map[string]bool, len(m.Servers))
	seenIDs := make(map[string]bool, len(m.Servers))
	seenURLs := make(map[string]bool, len(m.Servers))

	for i, s := range m.Servers {
		pfx := fmt.Sprintf("sf_runtime.mcp.servers[%d]", i)
		if !mcpServerIDRe.MatchString(s.ID) {
			return mcpInvalid(pfx + ".id must be 'mcp_' followed by 26 lowercase Crockford base32 characters")
		}
		if seenIDs[s.ID] {
			return mcpInvalid("duplicate server id in sf_runtime.mcp.servers")
		}
		seenIDs[s.ID] = true

		if s.Name == "" || len(s.Name) > MaxMCPNameLength || !mcpNameRe.MatchString(s.Name) {
			return mcpInvalid(pfx + ".name must match ^[a-z0-9]+(?:-[a-z0-9]+)*$ and be <= 64 chars")
		}
		if seenNames[s.Name] {
			return mcpInvalid("duplicate server name in sf_runtime.mcp.servers")
		}
		seenNames[s.Name] = true

		if strings.TrimSpace(s.DisplayName) == "" || len(s.DisplayName) > MaxMCPDisplayNameLen || hasControlChars(s.DisplayName) {
			return mcpInvalid(pfx + ".display_name must be 1 to 128 characters without control characters")
		}
		if s.Description == nil {
			return mcpInvalid(pfx + ".description is required")
		}
		if len(*s.Description) > MaxMCPDescriptionLen {
			return mcpInvalid(pfx + ".description exceeds 1024 characters")
		}
		if s.Transport != MCPTransportStreamHTTP {
			return mcpInvalid(pfx + ".transport must be 'streamable-http'")
		}
		if s.ToolPrefix != "" {
			if len(s.ToolPrefix) > MaxMCPNameLength || !mcpNameRe.MatchString(s.ToolPrefix) {
				return mcpInvalid(pfx + ".tool_prefix must match ^[a-z0-9]+(?:-[a-z0-9]+)*$ and be <= 64 chars")
			}
		}

		srvURL, err := validateCleanHTTPURL(s.URL, pfx+".url")
		if err != nil {
			return mcpInvalid(err.Error())
		}
		if normalizedOrigin(srvURL) != baseOrigin {
			return mcpInvalid(pfx + ".url origin must match sf_runtime.mcp.proxy_base_url")
		}
		if srvURL.RawPath != "" && srvURL.RawPath != srvURL.Path {
			return mcpInvalid(pfx + ".url must not contain percent-encoded path segments")
		}
		actualSegments := strings.Split(srvURL.Path, "/")
		if len(actualSegments) != len(baseSegments)+1 {
			return mcpInvalid(pfx + ".url must match {proxy_base_url}/{handle}")
		}
		for j := range baseSegments {
			if actualSegments[j] != baseSegments[j] {
				return mcpInvalid(pfx + ".url must match {proxy_base_url}/{handle}")
			}
		}
		handle := actualSegments[len(actualSegments)-1]
		if !mcpHandleRe.MatchString(handle) {
			return mcpInvalid(pfx + ".url handle is invalid")
		}
		canonicalURL := baseOrigin + srvURL.Path
		if seenURLs[canonicalURL] {
			return mcpInvalid("duplicate server url in sf_runtime.mcp.servers")
		}
		seenURLs[canonicalURL] = true
	}
	return nil
}

func normalizedOrigin(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return scheme + "://" + host + ":" + port
}

// IsMCPConfigError unwraps err and returns the MCPConfigError if present.
func IsMCPConfigError(err error) (*MCPConfigError, bool) {
	var target *MCPConfigError
	if errors.As(err, &target) {
		return target, true
	}
	return nil, false
}
