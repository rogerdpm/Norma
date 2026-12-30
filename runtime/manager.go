package runtime

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/norma/contracts"
	"github.com/Autumn-27/norma/observability"
)

// RunManager sentinel errors.
var (
	ErrRunExists     = errors.New("run already exists")
	ErrRunNotFound   = errors.New("run not found")
	ErrRunNotRunning = errors.New("run is not running")
)

type managedRun struct {
	mu            sync.Mutex
	runID         string
	sessionID     string
	status        contracts.RunStatus
	result        *contracts.RunResult
	errorCategory string
	cancel        context.CancelFunc
	startedAt     time.Time
}

// RunManager owns process-local async execution for REST /v1/runs endpoints.
type RunManager struct {
	harness contracts.AgentHarness
	metrics *observability.Metrics
	mu      sync.RWMutex
	runs    map[string]*managedRun
}

// NewRunManager creates a RunManager backed by the injected AgentHarness.
func NewRunManager(h contracts.AgentHarness, metrics *observability.Metrics) *RunManager {
	if metrics == nil {
		metrics = observability.NewMetrics()
	}
	return &RunManager{
		harness: h,
		metrics: metrics,
		runs:    make(map[string]*managedRun),
	}
}

// Start begins task in the background and returns the initial running RunResponse.
// REST runs have no interactive approver, so approval-required tools fail closed.
func (m *RunManager) Start(task contracts.HarnessTask) (contracts.RunResponse, error) {
	m.mu.Lock()
	if _, exists := m.runs[task.RunID]; exists {
		m.mu.Unlock()
		return contracts.RunResponse{}, ErrRunExists
	}
	ctx, cancel := context.WithCancel(context.Background())
	mr := &managedRun{
		runID:     task.RunID,
		sessionID: task.SessionID,
		status:    contracts.StatusRunning,
		cancel:    cancel,
		startedAt: time.Now(),
	}
	m.runs[task.RunID] = mr
	m.mu.Unlock()

	evCh, err := m.harness.Start(ctx, task, nil)
	if err != nil {
		cancel()
		m.mu.Lock()
		delete(m.runs, task.RunID)
		m.mu.Unlock()
		return contracts.RunResponse{}, err
	}
	_ = m.metrics.RecordRun("started")

	go m.collect(mr, evCh)
	return contracts.RunResponse{
		RunID:     mr.runID,
		SessionID: mr.sessionID,
		Status:    contracts.StatusRunning,
	}, nil
}

func (m *RunManager) collect(mr *managedRun, evCh <-chan contracts.HarnessEvent) {
	var textBuf strings.Builder
	var lastResult *contracts.RunResult
	var terminalStatus contracts.RunStatus
	var errCategory string

	for ev := range evCh {
		switch ev.Kind {
		case contracts.EventTextDelta:
			if textBuf.Len() < 1_000_000 {
				textBuf.WriteString(ev.TextDelta)
			}
		case contracts.EventToolStart:
			mr.mu.Lock()
			if !mr.status.IsTerminal() {
				mr.status = contracts.StatusWaitingForTool
			}
			mr.mu.Unlock()
		case contracts.EventToolEnd:
			mr.mu.Lock()
			if !mr.status.IsTerminal() {
				mr.status = contracts.StatusRunning
			}
			mr.mu.Unlock()
		case contracts.EventCompleted:
			terminalStatus = contracts.StatusCompleted
			if ev.Result != nil {
				cp := *ev.Result
				cp.SessionID = mr.sessionID
				if cp.Artifacts == nil {
					cp.Artifacts = []contracts.Artifact{}
				}
				lastResult = &cp
			} else {
				lastResult = &contracts.RunResult{
					SessionID:   mr.sessionID,
					FinalOutput: textBuf.String(),
					Artifacts:   []contracts.Artifact{},
					Success:     true,
				}
			}
		case contracts.EventError:
			errCategory = truncateCategory(ev.Category)
			switch strings.ToLower(ev.Category) {
			case "cancelled":
				terminalStatus = contracts.StatusCancelled
			case "timeout":
				terminalStatus = contracts.StatusTimedOut
			default:
				terminalStatus = contracts.StatusFailed
			}
			lastResult = &contracts.RunResult{
				SessionID:   mr.sessionID,
				FinalOutput: textBuf.String(),
				Artifacts:   []contracts.Artifact{},
				Success:     false,
			}
		}
	}

	mr.mu.Lock()
	defer mr.mu.Unlock()
	if mr.status.IsTerminal() {
		return
	}
	if terminalStatus == "" {
		terminalStatus = contracts.StatusFailed
		errCategory = "runtime"
	}
	mr.status = terminalStatus
	mr.result = lastResult
	mr.errorCategory = errCategory
	m.metrics.RecordRunLatency(time.Since(mr.startedAt))
	switch terminalStatus {
	case contracts.StatusCompleted:
		_ = m.metrics.RecordRun("success")
	case contracts.StatusCancelled:
		_ = m.metrics.RecordRun("cancelled")
	case contracts.StatusTimedOut:
		m.metrics.RecordTimeout()
		_ = m.metrics.RecordRun("error")
	default:
		_ = m.metrics.RecordRun("error")
	}
}

// Get returns the current RunResponse snapshot (with Result when includeResult is true).
func (m *RunManager) Get(runID string, includeResult bool) (contracts.RunResponse, error) {
	m.mu.RLock()
	mr, ok := m.runs[runID]
	m.mu.RUnlock()
	if !ok {
		return contracts.RunResponse{}, ErrRunNotFound
	}
	mr.mu.Lock()
	defer mr.mu.Unlock()
	resp := contracts.RunResponse{
		RunID:         mr.runID,
		SessionID:     mr.sessionID,
		Status:        mr.status,
		ErrorCategory: mr.errorCategory,
	}
	if includeResult && mr.result != nil {
		cp := *mr.result
		resp.Result = &cp
	}
	return resp, nil
}

// Cancel stops a running task and transitions it to StatusCancelled.
func (m *RunManager) Cancel(runID string) (contracts.RunResponse, error) {
	m.mu.RLock()
	mr, ok := m.runs[runID]
	m.mu.RUnlock()
	if !ok {
		return contracts.RunResponse{}, ErrRunNotFound
	}
	mr.mu.Lock()
	if mr.status.IsTerminal() {
		mr.mu.Unlock()
		return contracts.RunResponse{}, ErrRunNotRunning
	}
	mr.status = contracts.StatusCancelled
	cancel := mr.cancel
	resp := contracts.RunResponse{
		RunID:     mr.runID,
		SessionID: mr.sessionID,
		Status:    contracts.StatusCancelled,
	}
	mr.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	_ = m.harness.Cancel(runID)
	_ = m.metrics.RecordRun("cancelled")
	return resp, nil
}

func truncateCategory(cat string) string {
	cat = strings.TrimSpace(cat)
	if len(cat) > 64 {
		return cat[:64]
	}
	return cat
}
