// Package runtime implements harness configuration, authentication, tenant
// isolation, async run lifecycle management, Software Factory topology
// heartbeats, and the Norma AgentHarness adapter matching agent_harnesses.
package runtime

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/norma/gitops"
	"github.com/Autumn-27/norma/mcp"
)

// Config holds all HARNESS_* and SF_* runtime settings.
type Config struct {
	Provider              string
	Model                 string
	BaseURL               string
	APIKeyEnv             string
	TimeoutMS             int
	MaxTurns              int
	WorkspaceRoot         string
	WorkspaceRootExplicit bool
	SandboxBackend        string
	Environment           string
	TestIdentityEnabled   bool
	ApprovalTools         map[string]bool
	MCPConfigPath         string
	Port                  int

	ServiceToken          string
	ControlPlaneURL       string
	TopologyServiceToken  string
	GatewayServiceToken   string
	AppVersion            string
	EnableNativeBashTools bool

	// Git checkout & limit settings (§4.3).
	GitCloneDepth          int
	GitCloneDepthSet       bool
	GitCloneConcurrency    int
	GitCloneTimeoutSecs    int
	GitCheckoutTimeoutSecs int
	GitMaxRepoMB           int64
	GitMaxTotalMB          int64
	GitCredentialHelper    string

	// Optional Runtime MCP timeout overrides (defaults: 20s server, 45s overall, 60s tool call).
	MCPServerConnectTimeout  time.Duration
	MCPOverallConnectTimeout time.Duration
	MCPToolCallTimeout       time.Duration
}

// ConfigFromEnv loads Config from environment variables using agent_harnesses conventions.
func ConfigFromEnv() Config {
	provider := strings.ToLower(strings.TrimSpace(os.Getenv("HARNESS_PROVIDER")))
	if provider == "" {
		provider = "anthropic"
	}
	model := strings.TrimSpace(os.Getenv("HARNESS_MODEL"))
	if model == "" {
		model = "unconfigured"
	}
	timeoutMS := 120000
	if raw := strings.TrimSpace(os.Getenv("HARNESS_TIMEOUT_MS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 3_600_000 {
			timeoutMS = n
		}
	}
	maxTurns := 50
	if raw := strings.TrimSpace(os.Getenv("HARNESS_MAX_TURNS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			maxTurns = n
		}
	}
	wsRoot, wsSet := os.LookupEnv("HARNESS_WORKSPACE_ROOT")
	wsRoot = strings.TrimSpace(wsRoot)
	if wsRoot == "" {
		wsRoot = "workspaces"
		wsSet = false
	}
	envName := strings.TrimSpace(os.Getenv("HARNESS_ENVIRONMENT"))
	if envName == "" {
		envName = "production"
	}
	port := 8004
	for _, key := range []string{"HARNESS_PORT", "PORT"} {
		if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
			if p, err := strconv.Atoi(raw); err == nil && p > 0 && p <= 65535 {
				port = p
				break
			}
		}
	}
	appVersion := "0.1.0"
	for _, key := range []string{"GIT_SHA", "APP_VERSION", "HARNESS_APP_VERSION"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			appVersion = v
			break
		}
	}

	gitDepth := 50
	gitDepthSet := false
	if raw, ok := os.LookupEnv("HARNESS_GIT_CLONE_DEPTH"); ok && strings.TrimSpace(raw) != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && n >= 0 {
			gitDepth = n
			gitDepthSet = true
		}
	}
	gitConcurrency := envInt("HARNESS_GIT_CLONE_CONCURRENCY", 3)
	gitCloneTimeout := envInt("HARNESS_GIT_CLONE_TIMEOUT_SECONDS", 60)
	gitCheckoutTimeout := envInt("HARNESS_GIT_CHECKOUT_TIMEOUT_SECONDS", 90)
	gitMaxRepoMB := int64(envInt("HARNESS_GIT_MAX_REPO_MB", 500))
	gitMaxTotalMB := int64(envInt("HARNESS_GIT_MAX_TOTAL_MB", 1024))

	return Config{
		Provider:               provider,
		Model:                  model,
		BaseURL:                strings.TrimSpace(os.Getenv("HARNESS_BASE_URL")),
		APIKeyEnv:              strings.TrimSpace(os.Getenv("HARNESS_API_KEY_ENV")),
		TimeoutMS:              timeoutMS,
		MaxTurns:               maxTurns,
		WorkspaceRoot:          wsRoot,
		WorkspaceRootExplicit:  wsSet,
		SandboxBackend:         strings.TrimSpace(os.Getenv("HARNESS_SANDBOX_BACKEND")),
		Environment:            envName,
		TestIdentityEnabled:    parseBoolEnv(os.Getenv("HARNESS_TEST_IDENTITY_ENABLED")),
		ApprovalTools:          ParseCSVSet(os.Getenv("HARNESS_APPROVAL_TOOLS")),
		MCPConfigPath:          strings.TrimSpace(os.Getenv("HARNESS_MCP_CONFIG_PATH")),
		Port:                   port,
		ServiceToken:           strings.TrimSpace(os.Getenv("SF_HARNESS_SERVICE_TOKEN")),
		ControlPlaneURL:        strings.TrimRight(strings.TrimSpace(os.Getenv("SF_CONTROL_PLANE_URL")), "/"),
		TopologyServiceToken:   strings.TrimSpace(os.Getenv("SF_TOPOLOGY_SERVICE_TOKEN")),
		GatewayServiceToken:    strings.TrimSpace(os.Getenv("SF_GATEWAY_SERVICE_TOKEN")),
		AppVersion:             appVersion,
		EnableNativeBashTools:  parseBoolEnv(os.Getenv("HARNESS_ENABLE_NATIVE_TOOLS")),
		GitCloneDepth:          gitDepth,
		GitCloneDepthSet:       gitDepthSet,
		GitCloneConcurrency:    gitConcurrency,
		GitCloneTimeoutSecs:    gitCloneTimeout,
		GitCheckoutTimeoutSecs: gitCheckoutTimeout,
		GitMaxRepoMB:           gitMaxRepoMB,
		GitMaxTotalMB:          gitMaxTotalMB,
		GitCredentialHelper:    strings.TrimSpace(os.Getenv("HARNESS_GIT_CREDENTIAL_HELPER")),
	}
}

// MCPOptions builds mcp.RuntimeOptions from Config with contract v1 defaults.
func (c Config) MCPOptions() mcp.RuntimeOptions {
	return mcp.RuntimeOptions{
		ServerConnectTimeout:  c.MCPServerConnectTimeout,
		OverallConnectTimeout: c.MCPOverallConnectTimeout,
		ToolCallTimeout:       c.MCPToolCallTimeout,
	}
}

// GitOptions builds gitops.Options from Config with contract v1 defaults.
func (c Config) GitOptions() gitops.Options {
	def := gitops.DefaultOptions()
	opts := gitops.Options{
		CloneDepth:          def.CloneDepth,
		CloneDepthSet:       true,
		CloneConcurrency:    c.GitCloneConcurrency,
		CloneTimeout:        time.Duration(c.GitCloneTimeoutSecs) * time.Second,
		CheckoutTimeout:     time.Duration(c.GitCheckoutTimeoutSecs) * time.Second,
		MaxRepoMB:           c.GitMaxRepoMB,
		MaxTotalMB:          c.GitMaxTotalMB,
		DiskPollInterval:    def.DiskPollInterval,
		CredentialHelperCmd: c.GitCredentialHelper,
	}
	if c.GitCloneDepthSet || c.GitCloneDepth > 0 {
		opts.CloneDepth = c.GitCloneDepth
	}
	if opts.CloneConcurrency <= 0 {
		opts.CloneConcurrency = def.CloneConcurrency
	}
	if opts.CloneTimeout <= 0 {
		opts.CloneTimeout = def.CloneTimeout
	}
	if opts.CheckoutTimeout <= 0 {
		opts.CheckoutTimeout = def.CheckoutTimeout
	}
	if opts.MaxRepoMB <= 0 {
		opts.MaxRepoMB = def.MaxRepoMB
	}
	if opts.MaxTotalMB <= 0 {
		opts.MaxTotalMB = def.MaxTotalMB
	}
	return opts
}

func envInt(key string, def int) int {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// DefaultTimeout returns the configured run timeout duration.
func (c Config) DefaultTimeout() time.Duration {
	if c.TimeoutMS <= 0 {
		return 120 * time.Second
	}
	return time.Duration(c.TimeoutMS) * time.Millisecond
}

// TopologyToken returns SF_TOPOLOGY_SERVICE_TOKEN or falls back to SF_GATEWAY_SERVICE_TOKEN.
func (c Config) TopologyToken() string {
	if c.TopologyServiceToken != "" {
		return c.TopologyServiceToken
	}
	return c.GatewayServiceToken
}

// IsReady matches agent_harnesses settings.is_ready semantics.
func (c Config) IsReady() bool {
	if strings.TrimSpace(c.ServiceToken) != "" {
		return true
	}
	if strings.TrimSpace(c.Model) == "" || c.Model == "unconfigured" {
		return false
	}
	if !c.WorkspaceRootExplicit || strings.TrimSpace(c.WorkspaceRoot) == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(c.Provider)) {
	case "openai", "anthropic", "openai-responses":
		return strings.TrimSpace(c.APIKeyEnv) != ""
	case "openai_compatible":
		return strings.TrimSpace(c.BaseURL) != ""
	case "ollama":
		return true
	default:
		return false
	}
}

// ResolveAPIKey looks up the API key dynamically from HARNESS_API_KEY_ENV
// (falling back to standard provider env vars if APIKeyEnv is empty).
func (c Config) ResolveAPIKey() string {
	if c.APIKeyEnv != "" {
		return os.Getenv(c.APIKeyEnv)
	}
	switch strings.ToLower(strings.TrimSpace(c.Provider)) {
	case "anthropic":
		return os.Getenv("ANTHROPIC_API_KEY")
	case "openai", "openai-responses", "openai_compatible":
		return os.Getenv("OPENAI_API_KEY")
	case "ollama":
		return "ollama"
	default:
		return ""
	}
}

// String redacts secrets so Config can be logged safely.
func (c Config) String() string {
	return fmt.Sprintf("Config{provider=%q model=%q env=%q ws=%q ready=%v}",
		c.Provider, c.Model, c.Environment, c.WorkspaceRoot, c.IsReady())
}

// ParseCSVSet splits a comma-separated list into a trimmed set.
func ParseCSVSet(raw string) map[string]bool {
	out := make(map[string]bool)
	for _, part := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out[s] = true
		}
	}
	return out
}

func parseBoolEnv(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}
