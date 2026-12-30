package runtime

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/Autumn-27/norma/contracts"
)

// Auth and ownership sentinel errors mapped cleanly by HTTP handlers.
var (
	ErrUnauthenticated    = errors.New("missing or invalid identity")
	ErrAuthUnconfigured   = errors.New("service authentication is not configured")
	ErrAccessDenied       = errors.New("access denied")
	ErrRunCollision       = errors.New("run ID collision")
	ErrNamespaceCollision = errors.New("run/session ID namespace collision")
	ErrSessionCollision   = errors.New("session ID collision")
)

// IdentityProvider authenticates requests using service_token or test-identity mode.
type IdentityProvider struct {
	cfg Config
}

// NewIdentityProvider builds an IdentityProvider from Config.
func NewIdentityProvider(cfg Config) *IdentityProvider {
	return &IdentityProvider{cfg: cfg}
}

// Verify extracts and verifies caller identity from HTTP headers.
func (ip *IdentityProvider) Verify(r *http.Request) (contracts.AuthorizationContext, error) {
	sessionHdr := cleanHeader(r.Header.Get("X-SF-Session-ID"))
	if sessionHdr == "" {
		sessionHdr = cleanHeader(r.Header.Get("X-Session-ID"))
	}
	runHdr := cleanHeader(r.Header.Get("X-SF-Run-ID"))
	orgHdr := cleanHeader(r.Header.Get("X-SF-Org-ID"))
	wsHdr := cleanHeader(r.Header.Get("X-SF-Workspace-ID"))

	token, ok := bearerToken(r.Header.Get("Authorization"))

	// 1. Service-token mode takes precedence whenever SF_HARNESS_SERVICE_TOKEN is set.
	if ip.cfg.ServiceToken != "" {
		if !ok || subtle.ConstantTimeCompare([]byte(token), []byte(ip.cfg.ServiceToken)) != 1 {
			return contracts.AuthorizationContext{}, ErrUnauthenticated
		}
		tenantID := orgHdr
		if tenantID == "" {
			tenantID = "sf-service"
		}
		principalID := "sf-service"
		if wsHdr != "" {
			principalID = "sf:" + wsHdr
		}
		return contracts.AuthorizationContext{
			TenantID:    tenantID,
			PrincipalID: principalID,
			SessionID:   sessionHdr,
			RunID:       runHdr,
			OrgID:       orgHdr,
			WorkspaceID: wsHdr,
			AuthMode:    "service_token",
		}, nil
	}

	// 2. Non-test environments fail closed with 503 when service auth is not configured.
	if !strings.EqualFold(strings.TrimSpace(ip.cfg.Environment), "test") {
		return contracts.AuthorizationContext{}, ErrAuthUnconfigured
	}

	// 3. Test-identity mode (HARNESS_ENVIRONMENT=test && HARNESS_TEST_IDENTITY_ENABLED=true).
	if !ip.cfg.TestIdentityEnabled {
		return contracts.AuthorizationContext{}, ErrUnauthenticated
	}
	if !ok || !strings.HasPrefix(token, "test-") {
		return contracts.AuthorizationContext{}, ErrUnauthenticated
	}
	tenant := strings.TrimSpace(strings.TrimPrefix(token, "test-"))
	if tenant == "" {
		return contracts.AuthorizationContext{}, ErrUnauthenticated
	}
	return contracts.AuthorizationContext{
		TenantID:    tenant,
		PrincipalID: "user-" + tenant,
		SessionID:   sessionHdr,
		RunID:       runHdr,
		OrgID:       orgHdr,
		WorkspaceID: wsHdr,
		AuthMode:    "test",
	}, nil
}

func bearerToken(hdr string) (string, bool) {
	parts := strings.SplitN(strings.TrimSpace(hdr), " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", false
	}
	tok := strings.TrimSpace(parts[1])
	if tok == "" {
		return "", false
	}
	return tok, true
}

func cleanHeader(v string) string {
	return strings.TrimSpace(v)
}

type sessionOwner struct {
	tenantID    string
	principalID string
}

type runOwner struct {
	tenantID    string
	sessionID   string
	principalID string
}

// OwnershipStore tracks REST run/session tenant+principal ownership and enforces
// namespace isolation matching agent_harnesses PolicyEngine.
type OwnershipStore struct {
	mu       sync.RWMutex
	sessions map[string]sessionOwner
	runs     map[string]runOwner
}

// NewOwnershipStore creates an OwnershipStore pre-seeded with standard contract
// fixture entries when seedFixtures is true (matches agent_harnesses health matrix).
func NewOwnershipStore(seedFixtures bool) *OwnershipStore {
	s := &OwnershipStore{
		sessions: make(map[string]sessionOwner),
		runs:     make(map[string]runOwner),
	}
	if seedFixtures {
		s.sessions["tenant-a-session-1"] = sessionOwner{tenantID: "tenant-a", principalID: "user-tenant-a"}
		s.sessions["tenant-b-session-1"] = sessionOwner{tenantID: "tenant-b", principalID: "user-tenant-b"}
		s.runs["tenant-a-run-1"] = runOwner{tenantID: "tenant-a", sessionID: "tenant-a-session-1", principalID: "user-tenant-a"}
		s.runs["tenant-b-run-1"] = runOwner{tenantID: "tenant-b", sessionID: "tenant-b-session-1", principalID: "user-tenant-b"}
	}
	return s
}

// RegisterRun validates and reserves runID and sessionID ownership atomically.
func (o *OwnershipStore) RegisterRun(ctx contracts.AuthorizationContext, runID, sessionID string) error {
	if strings.TrimSpace(ctx.TenantID) == "" || strings.TrimSpace(ctx.PrincipalID) == "" {
		return ErrAccessDenied
	}
	if ctx.SessionID != "" && ctx.SessionID != sessionID {
		return ErrAccessDenied
	}
	if ctx.RunID != "" && ctx.RunID != runID {
		return ErrAccessDenied
	}

	o.mu.Lock()
	defer o.mu.Unlock()

	if _, exists := o.runs[runID]; exists {
		return ErrRunCollision
	}
	if runID == sessionID {
		return ErrNamespaceCollision
	}
	if _, exists := o.sessions[runID]; exists {
		return ErrNamespaceCollision
	}
	if _, exists := o.runs[sessionID]; exists {
		return ErrNamespaceCollision
	}
	if owner, exists := o.sessions[sessionID]; exists {
		if owner.tenantID != ctx.TenantID || owner.principalID != ctx.PrincipalID {
			return ErrSessionCollision
		}
	} else {
		o.sessions[sessionID] = sessionOwner{tenantID: ctx.TenantID, principalID: ctx.PrincipalID}
	}
	o.runs[runID] = runOwner{tenantID: ctx.TenantID, sessionID: sessionID, principalID: ctx.PrincipalID}
	return nil
}

// ReleaseRun removes a reserved runID (e.g. if run start fails after registration).
func (o *OwnershipStore) ReleaseRun(runID string) {
	o.mu.Lock()
	delete(o.runs, runID)
	o.mu.Unlock()
}

// AuthorizeRun checks tenant, principal, and required X-Session-ID ownership for run:get / run:cancel.
func (o *OwnershipStore) AuthorizeRun(ctx contracts.AuthorizationContext, runID string) (exists bool, allowed bool) {
	o.mu.RLock()
	owner, ok := o.runs[runID]
	o.mu.RUnlock()
	if !ok {
		return false, false
	}
	if strings.TrimSpace(ctx.TenantID) == "" || strings.TrimSpace(ctx.PrincipalID) == "" || strings.TrimSpace(ctx.SessionID) == "" {
		return true, false
	}
	if ctx.RunID != "" && ctx.RunID != runID {
		return true, false
	}
	if owner.tenantID != ctx.TenantID || owner.principalID != ctx.PrincipalID || owner.sessionID != ctx.SessionID {
		return true, false
	}
	return true, true
}

// AuthorizeSession checks tenant, principal, and optional X-Session-ID for session:* / checkpoint:*.
func (o *OwnershipStore) AuthorizeSession(ctx contracts.AuthorizationContext, sessionID string) bool {
	if strings.TrimSpace(ctx.TenantID) == "" || strings.TrimSpace(ctx.PrincipalID) == "" || strings.TrimSpace(sessionID) == "" {
		return false
	}
	if ctx.SessionID != "" && ctx.SessionID != sessionID {
		return false
	}
	o.mu.RLock()
	owner, ok := o.sessions[sessionID]
	o.mu.RUnlock()
	if !ok {
		return false
	}
	return owner.tenantID == ctx.TenantID && owner.principalID == ctx.PrincipalID
}
