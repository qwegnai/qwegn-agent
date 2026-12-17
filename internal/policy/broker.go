package policy

import (
	"errors"
	"sync"
	"time"
)

var (
	ErrApprovalNotPending = errors.New("policy: approval is not pending")
	ErrApprovalDuplicate  = errors.New("policy: approval id already registered")
)

// Resolution represents the outcome of an interactive approval wait.
type Resolution uint8

const (
	ResolutionUnknown Resolution = iota
	ResolutionApproveOnce
	ResolutionApproveSession
	ResolutionDeny
	ResolutionExpired
)

// ApprovalOutcome carries the resolved decision and timestamp waking a blocked tool run.
type ApprovalOutcome struct {
	Resolution Resolution
	ResolvedAt time.Time
}

type pendingEntry struct {
	sessionID string
	ch        chan ApprovalOutcome
	timer     *time.Timer
	done      bool
}

// ApprovalBroker wakes blocked tool runs via a buffered-1 channel per pending approval
// and stops expiry timers cleanly on Resolve or CancelSession (zero goroutine/timer leaks).
// SQLite atomic ResolveApproval remains the sole durable concurrency arbiter.
type ApprovalBroker struct {
	mu         sync.Mutex
	defaultTTL time.Duration
	pending    map[string]*pendingEntry
}

// NewApprovalBroker constructs an ApprovalBroker with defaultTTL fallback.
func NewApprovalBroker(defaultTTL time.Duration) *ApprovalBroker {
	if defaultTTL <= 0 {
		defaultTTL = 300 * time.Second
	}
	return &ApprovalBroker{
		defaultTTL: defaultTTL,
		pending:    make(map[string]*pendingEntry),
	}
}

// Register registers approvalID for sessionID and returns a buffered-1 outcome channel.
func (b *ApprovalBroker) Register(approvalID, sessionID string, ttl time.Duration) (<-chan ApprovalOutcome, error) {
	if approvalID == "" {
		return nil, errors.New("policy: approvalID must not be empty")
	}
	if ttl <= 0 {
		ttl = b.defaultTTL
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if _, exists := b.pending[approvalID]; exists {
		return nil, ErrApprovalDuplicate
	}

	entry := &pendingEntry{
		sessionID: sessionID,
		ch:        make(chan ApprovalOutcome, 1),
	}
	entry.timer = time.AfterFunc(ttl, func() {
		b.expire(approvalID)
	})
	b.pending[approvalID] = entry
	return entry.ch, nil
}

// Resolve delivers outcome to a pending approval waiter and stops its expiry timer.
func (b *ApprovalBroker) Resolve(approvalID string, outcome ApprovalOutcome) error {
	b.mu.Lock()
	entry, ok := b.pending[approvalID]
	if !ok || entry.done {
		b.mu.Unlock()
		return ErrApprovalNotPending
	}
	entry.done = true
	delete(b.pending, approvalID)
	entry.timer.Stop()
	b.mu.Unlock()

	entry.ch <- outcome
	close(entry.ch)
	return nil
}

// CancelSession expires/cancels all pending approvals belonging to sessionID and stops their timers.
func (b *ApprovalBroker) CancelSession(sessionID string) {
	now := time.Now().UTC()

	b.mu.Lock()
	var canceled []*pendingEntry
	for id, entry := range b.pending {
		if entry.sessionID != sessionID || entry.done {
			continue
		}
		entry.done = true
		entry.timer.Stop()
		delete(b.pending, id)
		canceled = append(canceled, entry)
	}
	b.mu.Unlock()

	for _, entry := range canceled {
		entry.ch <- ApprovalOutcome{Resolution: ResolutionExpired, ResolvedAt: now}
		close(entry.ch)
	}
}

// PendingCount returns the number of currently registered pending approvals.
func (b *ApprovalBroker) PendingCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pending)
}

func (b *ApprovalBroker) expire(approvalID string) {
	now := time.Now().UTC()

	b.mu.Lock()
	entry, ok := b.pending[approvalID]
	if !ok || entry.done {
		b.mu.Unlock()
		return
	}
	entry.done = true
	delete(b.pending, approvalID)
	b.mu.Unlock()

	entry.ch <- ApprovalOutcome{Resolution: ResolutionExpired, ResolvedAt: now}
	close(entry.ch)
}
