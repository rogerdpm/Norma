package runtime

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// Topology heartbeat defaults matching agent_runtime/topology.py.
const (
	DefaultHeartbeatInterval = 15 * time.Second
	DefaultLeaseSeconds      = 45
	DefaultHeartbeatTimeout  = 5 * time.Second
	DefaultShutdownTimeout   = 3 * time.Second
)

// TopologyHeartbeat sends periodic Software Factory execution-plane heartbeats
// and best-effort deregistration on shutdown.
type TopologyHeartbeat struct {
	controlPlaneURL string
	token           string
	instanceID      string
	component       string
	role            string
	plane           string
	version         string
	interval        time.Duration
	leaseSeconds    int
	dependsOn       []string
	client          *http.Client
	logger          *slog.Logger

	mu     sync.Mutex
	cancel context.CancelFunc
	doneCh chan struct{}
}

// TopologyOptions configures TopologyHeartbeat.
type TopologyOptions struct {
	ControlPlaneURL string
	Token           string
	InstanceID      string
	Role            string
	Version         string
	Interval        time.Duration
	LeaseSeconds    int
	HTTPClient      *http.Client
	Logger          *slog.Logger
}

// NewTopologyHeartbeat returns nil if either ControlPlaneURL or Token is blank.
func NewTopologyHeartbeat(opts TopologyOptions) *TopologyHeartbeat {
	base := strings.TrimRight(strings.TrimSpace(opts.ControlPlaneURL), "/")
	tok := strings.TrimSpace(opts.Token)
	if base == "" || tok == "" {
		return nil
	}
	id := strings.TrimSpace(opts.InstanceID)
	if id == "" {
		b := make([]byte, 16)
		_, _ = rand.Read(b)
		id = hex.EncodeToString(b)
	}
	role := strings.TrimSpace(opts.Role)
	if role == "" {
		role = "norma"
	}
	ver := strings.TrimSpace(opts.Version)
	if ver == "" {
		ver = "0.1.0"
	}
	interval := opts.Interval
	if interval <= 0 {
		interval = DefaultHeartbeatInterval
	}
	lease := opts.LeaseSeconds
	if lease <= 0 {
		lease = DefaultLeaseSeconds
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: DefaultHeartbeatTimeout}
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &TopologyHeartbeat{
		controlPlaneURL: base,
		token:           tok,
		instanceID:      id,
		component:       "agent_harnesses",
		role:            role,
		plane:           "execution_plane",
		version:         ver,
		interval:        interval,
		leaseSeconds:    lease,
		dependsOn:       []string{"component:sf_proxy_service:gateway"},
		client:          client,
		logger:          logger,
	}
}

// InstanceID returns the unique instance identifier used in heartbeat payloads.
func (t *TopologyHeartbeat) InstanceID() string { return t.instanceID }

// Start launches the background heartbeat loop.
func (t *TopologyHeartbeat) Start(ctx context.Context) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.cancel != nil {
		t.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	doneCh := make(chan struct{})
	t.cancel = cancel
	t.doneCh = doneCh
	t.mu.Unlock()

	go func() {
		defer close(doneCh)
		t.sendOnce(runCtx)
		ticker := time.NewTicker(t.interval)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				t.sendOnce(runCtx)
			}
		}
	}()
}

// Stop halts the heartbeat loop and sends a best-effort DELETE deregistration.
func (t *TopologyHeartbeat) Stop(ctx context.Context) {
	if t == nil {
		return
	}
	t.mu.Lock()
	cancel := t.cancel
	doneCh := t.doneCh
	t.cancel = nil
	t.doneCh = nil
	t.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if doneCh != nil {
		<-doneCh
	}

	dctx, dcancel := context.WithTimeout(ctx, DefaultShutdownTimeout)
	defer dcancel()
	url := t.controlPlaneURL + "/internal/v1/topology/instances/" + t.instanceID
	req, err := http.NewRequestWithContext(dctx, http.MethodDelete, url, nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+t.token)
	resp, err := t.client.Do(req)
	if err != nil {
		t.logger.Warn("topology deregistration failed", "error", err.Error())
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
}

func (t *TopologyHeartbeat) sendOnce(ctx context.Context) {
	hostname, err := os.Hostname()
	if err != nil || strings.TrimSpace(hostname) == "" {
		hostname = "unknown"
	}
	if len(hostname) > 255 {
		hostname = hostname[:255]
	}
	// lease_seconds is retained for agent_harnesses parity. sf-api currently
	// ignores the field on POST /internal/v1/topology/heartbeat; leaving it is
	// harmless and keeps payloads aligned with the Python harnesses.
	payload := map[string]any{
		"instance_id":   t.instanceID,
		"component":     t.component,
		"role":          t.role,
		"plane":         t.plane,
		"hostname":      hostname,
		"version":       t.version,
		"lease_seconds": t.leaseSeconds,
		"metadata": map[string]any{
			"depends_on": t.dependsOn,
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, DefaultHeartbeatTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, t.controlPlaneURL+"/internal/v1/topology/heartbeat", bytes.NewReader(raw))
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+t.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.client.Do(req)
	if err != nil {
		t.logger.Warn("topology heartbeat failed", "error", err.Error())
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode >= 400 {
		t.logger.Warn("topology heartbeat rejected", "status", resp.StatusCode)
	}
}
