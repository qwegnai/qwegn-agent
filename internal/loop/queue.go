package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/store"
)

// QueuedMessageMode controls whether a message waits for turn completion or injects mid-turn.
type QueuedMessageMode string

const (
	QueueModeQueue QueuedMessageMode = "queue"
	QueueModeSteer QueuedMessageMode = "steer"

	maxQueuedMessagesPerSession = 20
)

// ErrQueueFull reports that a session has reached its bounded queued-message limit.
var ErrQueueFull = errors.New("loop: session message queue is full")

// QueuedMessage represents one pending follow-up or mid-turn steering message.
type QueuedMessage struct {
	ID          string            `json:"id"`
	SessionID   string            `json:"session_id"`
	Mode        QueuedMessageMode `json:"mode"`
	Content     string            `json:"content"`
	ContextRefs []ContextRef      `json:"context_refs,omitempty"`
	CreatedAt   time.Time         `json:"created_at"`
}

func normalizeQueuedMode(mode QueuedMessageMode) (QueuedMessageMode, error) {
	trimmed := QueuedMessageMode(strings.TrimSpace(string(mode)))
	if trimmed == "" {
		return QueueModeQueue, nil
	}
	if trimmed != QueueModeQueue && trimmed != QueueModeSteer {
		return "", fmt.Errorf("%w: queue mode must be queue or steer", ErrInvalidTurnInput)
	}
	return trimmed, nil
}

// ListQueue returns a snapshot copy of queued and steering messages for sessionID.
func (m *Manager) ListQueue(sessionID string) []QueuedMessage {
	m.queueMu.Lock()
	defer m.queueMu.Unlock()
	return cloneQueueDTOs(m.queues[sessionID])
}

// EnqueueMessage appends a follow-up or steering message for sessionID and wakes idle sessions immediately.
func (m *Manager) EnqueueMessage(
	ctx context.Context,
	sessionID, content string,
	mode QueuedMessageMode,
	refs []ContextRef,
) (QueuedMessage, error) {
	if _, err := m.store.GetSession(ctx, sessionID); err != nil {
		return QueuedMessage{}, err
	}
	trimmed := strings.TrimSpace(content)
	if trimmed == "" && len(refs) == 0 {
		return QueuedMessage{}, fmt.Errorf("%w: queued message content is required", ErrInvalidTurnInput)
	}
	normMode, err := normalizeQueuedMode(mode)
	if err != nil {
		return QueuedMessage{}, err
	}

	item := &QueuedMessage{
		ID:          store.NewID(),
		SessionID:   sessionID,
		Mode:        normMode,
		Content:     trimmed,
		ContextRefs: append([]ContextRef(nil), refs...),
		CreatedAt:   m.nowFn().UTC(),
	}

	m.queueMu.Lock()
	if len(m.queues[sessionID]) >= maxQueuedMessagesPerSession {
		m.queueMu.Unlock()
		return QueuedMessage{}, ErrQueueFull
	}
	m.queues[sessionID] = append(m.queues[sessionID], item)
	snap := cloneQueueDTOs(m.queues[sessionID])
	m.queueMu.Unlock()

	m.emitQueueUpdated(sessionID, snap)
	m.maybeStartNextQueuedTurn(sessionID)
	return cloneOneQueued(*item), nil
}

// UpdateQueuedMessage edits content and/or promotes/demotes mode of a queued item.
func (m *Manager) UpdateQueuedMessage(
	sessionID, itemID string,
	content *string,
	mode *QueuedMessageMode,
) (QueuedMessage, error) {
	var newMode *QueuedMessageMode
	if mode != nil {
		nm, err := normalizeQueuedMode(*mode)
		if err != nil {
			return QueuedMessage{}, err
		}
		newMode = &nm
	}
	if content != nil && strings.TrimSpace(*content) == "" {
		return QueuedMessage{}, fmt.Errorf("%w: queued message content cannot be empty", ErrInvalidTurnInput)
	}

	m.queueMu.Lock()
	q := m.queues[sessionID]
	var updated *QueuedMessage
	for _, item := range q {
		if item.ID == itemID {
			if content != nil {
				item.Content = strings.TrimSpace(*content)
			}
			if newMode != nil {
				item.Mode = *newMode
			}
			updated = item
			break
		}
	}
	if updated == nil {
		m.queueMu.Unlock()
		return QueuedMessage{}, store.ErrNotFound
	}
	out := cloneOneQueued(*updated)
	snap := cloneQueueDTOs(q)
	m.queueMu.Unlock()

	m.emitQueueUpdated(sessionID, snap)
	m.maybeStartNextQueuedTurn(sessionID)
	return out, nil
}

// DeleteQueuedMessage removes itemID from sessionID's pending queue.
func (m *Manager) DeleteQueuedMessage(sessionID, itemID string) error {
	m.queueMu.Lock()
	q := m.queues[sessionID]
	idx := -1
	for i, item := range q {
		if item.ID == itemID {
			idx = i
			break
		}
	}
	if idx < 0 {
		m.queueMu.Unlock()
		return store.ErrNotFound
	}
	q = append(q[:idx], q[idx+1:]...)
	if len(q) == 0 {
		delete(m.queues, sessionID)
	} else {
		m.queues[sessionID] = q
	}
	snap := cloneQueueDTOs(m.queues[sessionID])
	m.queueMu.Unlock()

	m.emitQueueUpdated(sessionID, snap)
	return nil
}

func (m *Manager) drainSteerMessages(ctx context.Context, sessionID, turnID string) bool {
	if ctx.Err() != nil {
		return false
	}
	m.queueMu.Lock()
	q := m.queues[sessionID]
	if len(q) == 0 {
		m.queueMu.Unlock()
		return false
	}
	var steered []*QueuedMessage
	remaining := make([]*QueuedMessage, 0, len(q))
	for _, item := range q {
		if item.Mode == QueueModeSteer {
			steered = append(steered, item)
		} else {
			remaining = append(remaining, item)
		}
	}
	if len(steered) == 0 {
		m.queueMu.Unlock()
		return false
	}
	if len(remaining) == 0 {
		delete(m.queues, sessionID)
	} else {
		m.queues[sessionID] = remaining
	}
	snap := cloneQueueDTOs(remaining)
	m.queueMu.Unlock()

	m.emitQueueUpdated(sessionID, snap)
	appendedAny := false
	for _, item := range steered {
		parts, err := m.buildUserParts(ctx, sessionID, TurnRequest{
			Content:     item.Content,
			ContextRefs: item.ContextRefs,
		})
		if err != nil {
			m.logger.Warn("steer message skipped due to invalid context", "session_id", sessionID, "error", err)
			continue
		}
		userMsg, err := m.store.AppendMessage(ctx, store.Message{
			SessionID: sessionID,
			Role:      store.RoleUser,
		}, parts)
		if err != nil {
			m.logger.Warn("steer message persist failed", "session_id", sessionID, "error", err)
			continue
		}
		for i := range parts {
			parts[i].MessageID = userMsg.ID
		}
		payload, _ := json.Marshal(map[string]any{
			"turn_id": turnID,
			"steered": true,
			"message": ToMessageDTO(userMsg, parts),
		})
		m.hub.Publish(sessionID, Event{
			TurnID:    turnID,
			Type:      "message.created",
			Payload:   payload,
			Timestamp: m.nowFn().UTC(),
		})
		appendedAny = true
	}
	return appendedAny
}

func (m *Manager) maybeStartNextQueuedTurn(sessionID string) {
	m.queueLaunchMu.Lock()
	defer m.queueLaunchMu.Unlock()

	m.mu.Lock()
	_, active := m.activeRuns[sessionID]
	_, busy := m.busySessions[sessionID]
	closed := m.closed
	m.mu.Unlock()
	if closed || active || busy {
		return
	}
	if sess, err := m.store.GetSession(context.Background(), sessionID); err != nil ||
		sess.Status == store.SessionRunning ||
		sess.Status == store.SessionAwaitingApproval ||
		sess.Status == store.SessionPaused ||
		sess.Status == store.SessionArchived {
		return
	}

	m.queueMu.Lock()
	q := m.queues[sessionID]
	if len(q) == 0 {
		m.queueMu.Unlock()
		return
	}
	next := q[0]
	if len(q) == 1 {
		delete(m.queues, sessionID)
	} else {
		m.queues[sessionID] = q[1:]
	}
	snap := cloneQueueDTOs(m.queues[sessionID])
	m.queueMu.Unlock()

	m.emitQueueUpdated(sessionID, snap)
	_, err := m.StartTurn(context.Background(), sessionID, TurnRequest{
		Content:     next.Content,
		ContextRefs: next.ContextRefs,
	})
	if err != nil {
		if errors.Is(err, ErrSessionBusy) {
			m.queueMu.Lock()
			m.queues[sessionID] = append([]*QueuedMessage{next}, m.queues[sessionID]...)
			snapRetry := cloneQueueDTOs(m.queues[sessionID])
			m.queueMu.Unlock()
			m.emitQueueUpdated(sessionID, snapRetry)
			return
		}
		m.emitWarning(sessionID, "QUEUE_DISPATCH_FAILED", err.Error(), nil)
	}
}

func (m *Manager) dropQueue(sessionID string) {
	m.queueMu.Lock()
	delete(m.queues, sessionID)
	m.queueMu.Unlock()
}

func (m *Manager) emitQueueUpdated(sessionID string, queue []QueuedMessage) {
	if queue == nil {
		queue = []QueuedMessage{}
	}
	payload, _ := json.Marshal(map[string]any{"queue": queue})
	m.hub.Publish(sessionID, Event{
		Type:      "queue.updated",
		Payload:   payload,
		Timestamp: m.nowFn().UTC(),
	})
}

func cloneQueueDTOs(items []*QueuedMessage) []QueuedMessage {
	out := make([]QueuedMessage, 0, len(items))
	for _, it := range items {
		out = append(out, cloneOneQueued(*it))
	}
	return out
}

func cloneOneQueued(it QueuedMessage) QueuedMessage {
	cp := it
	cp.ContextRefs = append([]ContextRef(nil), it.ContextRefs...)
	return cp
}
