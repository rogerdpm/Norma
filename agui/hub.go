package agui

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"maps"
	"sync"
	"time"

	"github.com/Autumn-27/norma/contracts"
)

const hubQueueSize = 256

type threadState string

const (
	stateIdle             threadState = "idle"
	stateRunning          threadState = "running"
	stateAwaitingApproval threadState = "awaiting_approval"
)

// PendingApproval represents one parked tool approval inside the Hub.
type PendingApproval struct {
	ID         string
	ToolName   string
	ToolCallID string
	Arguments  map[string]any
	ExpiresAt  time.Time
	announced  bool
	decisionCh chan contracts.ApprovalDecision
}

// FeedItem is delivered from the Hub to the SSE stream mapper.
type FeedItem struct {
	Event     *contracts.HarnessEvent
	Approvals []*PendingApproval
}

type ownerKey struct {
	tenantID    string
	principalID string
}

type threadEntry struct {
	id           string
	owner        ownerKey
	stateless    bool
	state        threadState
	harnessRunID string
	lastUsed     time.Time
	queue        chan FeedItem
	doneCh       chan struct{}
	runCancel    context.CancelFunc

	openToolCalls map[string][]string // toolName -> FIFO of unassigned open toolCallIDs
	pending       map[string]*PendingApproval
	expired       map[string]bool
	settleTimer   *time.Timer
	attached      bool
}

// Feed is an active consumer handle on a Hub thread or stateless run.
type Feed struct {
	hub      *Hub
	entry    *threadEntry
	runID    string
	threadID string
	parentID string
	done     bool
	mu       sync.Mutex
	closed   bool
}

// Next blocks until the next FeedItem arrives, ctx is cancelled, or the feed ends.
func (f *Feed) Next(ctx context.Context) (FeedItem, bool, error) {
	f.hub.markAttached(f.entry)
	select {
	case <-ctx.Done():
		return FeedItem{}, false, ctx.Err()
	case item, ok := <-f.entry.queue:
		if !ok {
			f.markDone()
			return FeedItem{}, false, nil
		}
		if len(item.Approvals) > 0 {
			f.markDone()
			return item, true, nil
		}
		if item.Event != nil && (item.Event.Kind == contracts.EventCompleted || item.Event.Kind == contracts.EventError) {
			f.markDone()
		}
		return item, true, nil
	}
}

func (f *Feed) markDone() {
	f.mu.Lock()
	f.done = true
	f.mu.Unlock()
}

// Close detaches the HTTP consumer. If the run is still actively running (not
// parked at an approval and not finished), it cancels the underlying harness run.
func (f *Feed) Close() {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.closed = true
	alreadyDone := f.done
	f.mu.Unlock()
	if !alreadyDone {
		f.hub.abandon(f.entry)
	}
}

// Hub manages stateful AG-UI threads, stateless SF runs, HITL approval parking,
// TTL expiration, thread eviction, and AgentCore /ping busy reporting.
type Hub struct {
	cfg       Config
	harness   contracts.AgentHarness
	mu        sync.Mutex
	threads   map[string]*threadEntry
	stateless map[string]*threadEntry
	now       func() time.Time
}

// NewHub creates an AG-UI Hub driving the supplied AgentHarness.
func NewHub(h contracts.AgentHarness, cfg Config) *Hub {
	return &Hub{
		cfg:       cfg.withDefaults(),
		harness:   h,
		threads:   make(map[string]*threadEntry),
		stateless: make(map[string]*threadEntry),
		now:       time.Now,
	}
}

// Busy reports whether any stateful thread or stateless run is currently active
// or parked awaiting approval (used by GET /ping -> HealthyBusy).
func (h *Hub) Busy() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, t := range h.threads {
		if t.state != stateIdle {
			return true
		}
	}
	for _, t := range h.stateless {
		if t.state != stateIdle {
			return true
		}
	}
	return false
}

// ThreadExists reports whether threadID already has an entry in the hub (used
// to decide whether to send full history or latest user message on stateful turns).
func (h *Hub) ThreadExists(threadID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.threads[threadID]
	return ok
}

// Start begins a new run on threadID (or an isolated stateless entry when task.StatelessHistory is true).
func (h *Hub) Start(principal contracts.AuthorizationContext, threadID, runID, parentRunID string, task contracts.HarnessTask) (*Feed, error) {
	owner := ownerKey{tenantID: principal.TenantID, principalID: principal.PrincipalID}

	h.mu.Lock()
	now := h.now()
	var entry *threadEntry
	if task.StatelessHistory {
		key := runID + ":" + randomHex(6)
		entry = &threadEntry{
			id:            key,
			owner:         owner,
			stateless:     true,
			state:         stateRunning,
			harnessRunID:  task.RunID,
			lastUsed:      now,
			queue:         make(chan FeedItem, hubQueueSize),
			doneCh:        make(chan struct{}),
			openToolCalls: make(map[string][]string),
			pending:       make(map[string]*PendingApproval),
			expired:       make(map[string]bool),
		}
		h.stateless[key] = entry
	} else {
		h.evictExpiredLocked(now)
		existing, ok := h.threads[threadID]
		if ok {
			if existing.owner != owner {
				h.mu.Unlock()
				return nil, AccessDeniedError("")
			}
			if existing.state != stateIdle {
				h.mu.Unlock()
				return nil, SessionBusyError("")
			}
			entry = existing
		} else {
			if len(h.threads) >= h.cfg.MaxThreads {
				if !h.evictOldestIdleLocked() {
					h.mu.Unlock()
					return nil, SessionBusyError("Too many active threads.")
				}
			}
			entry = &threadEntry{
				id:    threadID,
				owner: owner,
			}
			h.threads[threadID] = entry
		}
		entry.state = stateRunning
		entry.harnessRunID = task.RunID
		entry.lastUsed = now
		entry.queue = make(chan FeedItem, hubQueueSize)
		entry.doneCh = make(chan struct{})
		entry.openToolCalls = make(map[string][]string)
		entry.pending = make(map[string]*PendingApproval)
		entry.expired = make(map[string]bool)
		entry.attached = false
	}
	h.mu.Unlock()

	runCtx, cancel := context.WithCancel(context.Background())
	entry.runCancel = cancel

	var onApproval contracts.ApprovalFunc
	if !task.StatelessHistory {
		onApproval = func(ctx context.Context, approvalID, toolName string, arguments map[string]any) (contracts.ApprovalDecision, error) {
			return h.askApproval(ctx, entry, approvalID, toolName, arguments)
		}
	}

	evCh, err := h.harness.Start(runCtx, task, onApproval)
	if err != nil {
		cancel()
		h.mu.Lock()
		if entry.stateless {
			delete(h.stateless, entry.id)
		} else {
			entry.state = stateIdle
			entry.lastUsed = h.now()
		}
		close(entry.queue)
		close(entry.doneCh)
		h.mu.Unlock()
		return nil, InternalError("Run could not be started.")
	}

	go h.pump(entry, evCh)
	feed := &Feed{hub: h, entry: entry, runID: runID, threadID: threadID, parentID: parentRunID}
	go h.guardAttach(feed, entry)
	return feed, nil
}

// Resume answers parked approval(s) on threadID and returns a Feed attached to
// the resumed harness run using the new runID.
func (h *Hub) Resume(principal contracts.AuthorizationContext, threadID, runID, parentRunID string, decisions map[string]contracts.ApprovalDecision) (*Feed, error) {
	owner := ownerKey{tenantID: principal.TenantID, principalID: principal.PrincipalID}

	h.mu.Lock()
	entry, ok := h.threads[threadID]
	if !ok {
		h.mu.Unlock()
		return nil, RunNotFoundError("")
	}
	if entry.owner != owner {
		h.mu.Unlock()
		return nil, AccessDeniedError("")
	}
	for id := range decisions {
		if entry.expired[id] {
			h.mu.Unlock()
			return nil, ApprovalExpiredError("")
		}
	}
	announced := make(map[string]*PendingApproval)
	for id, p := range entry.pending {
		if p.announced {
			announced[id] = p
		}
	}
	if len(announced) == 0 {
		h.mu.Unlock()
		return nil, RunNotFoundError("")
	}
	for id := range decisions {
		if _, ok := announced[id]; !ok {
			h.mu.Unlock()
			return nil, ValidationFailedError("Unknown approval id.")
		}
	}
	for id := range announced {
		if _, ok := decisions[id]; !ok {
			h.mu.Unlock()
			return nil, ValidationFailedError("Every pending approval must be answered.")
		}
	}

	entry.state = stateRunning
	entry.lastUsed = h.now()
	entry.attached = false
	toResolve := make([]struct {
		p *PendingApproval
		d contracts.ApprovalDecision
	}, 0, len(announced))
	for id, p := range announced {
		delete(entry.pending, id)
		toResolve = append(toResolve, struct {
			p *PendingApproval
			d contracts.ApprovalDecision
		}{p: p, d: decisions[id]})
	}
	h.mu.Unlock()

	for _, item := range toResolve {
		select {
		case item.p.decisionCh <- item.d:
		default:
		}
	}

	feed := &Feed{hub: h, entry: entry, runID: runID, threadID: threadID, parentID: parentRunID}
	go h.guardAttach(feed, entry)
	return feed, nil
}

func (h *Hub) askApproval(ctx context.Context, entry *threadEntry, approvalID, toolName string, arguments map[string]any) (contracts.ApprovalDecision, error) {
	if approvalID == "" {
		approvalID = "apr-" + randomHex(8)
	}
	argsCopy := make(map[string]any, len(arguments))
	maps.Copy(argsCopy, arguments)

	h.mu.Lock()
	var callID string
	if ids := entry.openToolCalls[toolName]; len(ids) > 0 {
		callID = ids[0]
		entry.openToolCalls[toolName] = ids[1:]
	}
	p := &PendingApproval{
		ID:         approvalID,
		ToolName:   toolName,
		ToolCallID: callID,
		Arguments:  argsCopy,
		ExpiresAt:  h.now().Add(h.cfg.ApprovalTimeout).UTC(),
		decisionCh: make(chan contracts.ApprovalDecision, 1),
	}
	entry.pending[approvalID] = p
	if entry.settleTimer == nil {
		entry.settleTimer = time.AfterFunc(h.cfg.InterruptSettle, func() {
			h.announcePending(entry)
		})
	}
	h.mu.Unlock()

	timer := time.NewTimer(h.cfg.ApprovalTimeout)
	defer timer.Stop()

	select {
	case dec := <-p.decisionCh:
		return dec, nil
	case <-timer.C:
		h.mu.Lock()
		delete(entry.pending, approvalID)
		entry.expired[approvalID] = true
		h.mu.Unlock()
		return contracts.ApprovalDecision{Approved: false, Reason: "expired"}, nil
	case <-ctx.Done():
		h.mu.Lock()
		delete(entry.pending, approvalID)
		h.mu.Unlock()
		return contracts.ApprovalDecision{Approved: false, Reason: "cancelled"}, ctx.Err()
	}
}

func (h *Hub) announcePending(entry *threadEntry) {
	h.mu.Lock()
	entry.settleTimer = nil
	var batch []*PendingApproval
	for _, p := range entry.pending {
		if !p.announced {
			p.announced = true
			batch = append(batch, p)
		}
	}
	if len(batch) == 0 {
		h.mu.Unlock()
		return
	}
	entry.state = stateAwaitingApproval
	entry.lastUsed = h.now()
	q := entry.queue
	doneCh := entry.doneCh
	h.mu.Unlock()

	select {
	case q <- FeedItem{Approvals: batch}:
	case <-doneCh:
	}
}

func (h *Hub) pump(entry *threadEntry, evCh <-chan contracts.HarnessEvent) {
	defer func() {
		h.mu.Lock()
		if entry.settleTimer != nil {
			entry.settleTimer.Stop()
			entry.settleTimer = nil
		}
		if entry.stateless {
			delete(h.stateless, entry.id)
		} else {
			entry.state = stateIdle
			entry.lastUsed = h.now()
			entry.pending = make(map[string]*PendingApproval)
		}
		close(entry.queue)
		close(entry.doneCh)
		h.mu.Unlock()
	}()

	for ev := range evCh {
		if ev.Kind == contracts.EventApprovalRequired {
			continue // Superseded by PendingApprovals batching.
		}
		if ev.Kind == contracts.EventToolStart && ev.ToolName != "" && ev.ToolCallID != "" {
			h.mu.Lock()
			entry.openToolCalls[ev.ToolName] = append(entry.openToolCalls[ev.ToolName], ev.ToolCallID)
			h.mu.Unlock()
		}
		cp := ev
		select {
		case entry.queue <- FeedItem{Event: &cp}:
		case <-entry.doneCh:
			return
		}
		if ev.Kind == contracts.EventCompleted || ev.Kind == contracts.EventError {
			return
		}
	}
}

func (h *Hub) markAttached(entry *threadEntry) {
	h.mu.Lock()
	entry.attached = true
	h.mu.Unlock()
}

func (h *Hub) guardAttach(feed *Feed, entry *threadEntry) {
	timer := time.NewTimer(h.cfg.AttachGrace)
	defer timer.Stop()
	select {
	case <-entry.doneCh:
	case <-timer.C:
		h.mu.Lock()
		attached := entry.attached
		h.mu.Unlock()
		if !attached {
			feed.Close()
		}
	}
}

func (h *Hub) abandon(entry *threadEntry) {
	h.mu.Lock()
	if entry.state != stateRunning {
		h.mu.Unlock()
		return
	}
	runID := entry.harnessRunID
	cancel := entry.runCancel
	h.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if runID != "" {
		_ = h.harness.Cancel(runID)
	}
}

func (h *Hub) evictExpiredLocked(now time.Time) {
	for id, t := range h.threads {
		if t.state == stateIdle && now.Sub(t.lastUsed) > h.cfg.ThreadIdleTTL {
			delete(h.threads, id)
		}
	}
}

func (h *Hub) evictOldestIdleLocked() bool {
	var oldestID string
	var oldestTime time.Time
	found := false
	for id, t := range h.threads {
		if t.state != stateIdle {
			continue
		}
		if !found || t.lastUsed.Before(oldestTime) {
			found = true
			oldestID = id
			oldestTime = t.lastUsed
		}
	}
	if found {
		delete(h.threads, oldestID)
	}
	return found
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
