package loop

import (
	"context"
	"encoding/json"
	"sync"
	"time"
)

const (
	// DefaultEventRingCapacity is the per-session in-RAM SSE ring capacity (Spec 02 §1.5).
	DefaultEventRingCapacity = 1024
	subscriberLiveBuffer     = 128
)

// Event represents one typed, monotonically sequenced session SSE event.
type Event struct {
	Seq       uint64          `json:"seq"`
	SessionID string          `json:"session_id"`
	TurnID    string          `json:"turn_id,omitempty"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	Timestamp time.Time       `json:"ts"`
}

// MarshalWireData serializes the flat SSE data JSON object merging base fields
// (seq, session_id, ts, optional turn_id) with event-specific fields from Payload.
func (e Event) MarshalWireData() ([]byte, error) {
	fields := make(map[string]any, 8)
	if len(e.Payload) > 0 {
		_ = json.Unmarshal(e.Payload, &fields)
	}
	fields["seq"] = e.Seq
	if e.SessionID != "" {
		fields["session_id"] = e.SessionID
	}
	ts := e.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	fields["ts"] = FormatTime(ts)
	if e.TurnID != "" {
		if _, exists := fields["turn_id"]; !exists {
			fields["turn_id"] = e.TurnID
		}
	}
	return json.Marshal(fields)
}

type subscriber struct {
	id     uint64
	ch     chan Event
	closed bool
}

type sessionRing struct {
	headSeq uint64
	buf     []Event
	start   int
	count   int
	subs    map[uint64]*subscriber
}

func newSessionRing(capacity int) *sessionRing {
	return &sessionRing{
		buf:  make([]Event, capacity),
		subs: make(map[uint64]*subscriber),
	}
}

func (r *sessionRing) push(ev Event) {
	capLen := len(r.buf)
	if r.count < capLen {
		idx := (r.start + r.count) % capLen
		r.buf[idx] = ev
		r.count++
		return
	}
	r.buf[r.start] = ev
	r.start = (r.start + 1) % capLen
}

func (r *sessionRing) oldestSeq() uint64 {
	if r.count == 0 {
		return 0
	}
	return r.buf[r.start].Seq
}

func (r *sessionRing) eventsAfter(afterSeq uint64) []Event {
	if r.count == 0 {
		return nil
	}
	capLen := len(r.buf)
	out := make([]Event, 0, r.count)
	for i := range r.count {
		ev := r.buf[(r.start+i)%capLen]
		if ev.Seq > afterSeq {
			out = append(out, ev)
		}
	}
	return out
}

// EventHub maintains per-session 1,024-event circular buffers, a global ring, and live fan-out subscribers.
type EventHub struct {
	mu         sync.Mutex
	capacity   int
	nextSub    uint64
	sessions   map[string]*sessionRing
	globalRing *sessionRing
}

// NewEventHub constructs an EventHub with ringCapacity (defaults to 1,024 when <= 0).
func NewEventHub(ringCapacity int) *EventHub {
	if ringCapacity <= 0 {
		ringCapacity = DefaultEventRingCapacity
	}
	return &EventHub{
		capacity:   ringCapacity,
		sessions:   make(map[string]*sessionRing),
		globalRing: newSessionRing(ringCapacity),
	}
}

// Publish assigns the next monotonic seq for sessionID, stores ev in the ring, and fans out
// non-blockingly to subscribers (closing slow subscribers whose buffers fill).
func (h *EventHub) Publish(sessionID string, ev Event) uint64 {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	ev.SessionID = sessionID

	h.mu.Lock()
	defer h.mu.Unlock()

	ring := h.getOrCreateRingLocked(sessionID)
	return h.publishToRingLocked(ring, ev)
}

func (h *EventHub) publishToRingLocked(ring *sessionRing, ev Event) uint64 {
	ring.headSeq++
	ev.Seq = ring.headSeq
	ring.push(ev)

	for id, sub := range ring.subs {
		if sub.closed {
			delete(ring.subs, id)
			continue
		}
		select {
		case sub.ch <- ev:
		default:
			sub.closed = true
			close(sub.ch)
			delete(ring.subs, id)
		}
	}
	return ev.Seq
}

// PublishGlobal publishes a daemon-wide event (such as automation.* or notification.*)
// to the global EventHub ring without clobbering any payload session_id field.
func (h *EventHub) PublishGlobal(ev Event) uint64 {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	ev.SessionID = ""

	h.mu.Lock()
	defer h.mu.Unlock()
	return h.publishToRingLocked(h.globalRing, ev)
}

// GlobalSnapshotSeq returns the latest published seq for the global ring (0 if none yet).
func (h *EventHub) GlobalSnapshotSeq() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.globalRing.headSeq
}

// SubscribeGlobal attaches a live event listener to the global EventHub ring.
func (h *EventHub) SubscribeGlobal(
	ctx context.Context,
	afterSeq *uint64,
) (ch <-chan Event, ringOldestSeq uint64, overflowed bool, unsubscribe func()) {
	h.mu.Lock()
	ch, ringOldestSeq, overflowed, subID := h.subscribeRingLocked(h.globalRing, afterSeq)
	h.mu.Unlock()
	return ch, ringOldestSeq, overflowed, h.makeGlobalUnsub(ctx, subID)
}

func (h *EventHub) subscribeRingLocked(ring *sessionRing, afterSeq *uint64) (chan Event, uint64, bool, uint64) {
	ringOldestSeq := ring.oldestSeq()
	var replay []Event
	overflowed := false
	if afterSeq != nil {
		cursor := *afterSeq
		switch {
		case cursor > ring.headSeq:
			overflowed = true
		case ringOldestSeq > 1 && cursor < ringOldestSeq-1:
			overflowed = true
		default:
			replay = ring.eventsAfter(cursor)
		}
	}
	bufSize := subscriberLiveBuffer + len(replay)
	subCh := make(chan Event, bufSize)
	for _, ev := range replay {
		subCh <- ev
	}
	h.nextSub++
	subID := h.nextSub
	ring.subs[subID] = &subscriber{id: subID, ch: subCh}
	return subCh, ringOldestSeq, overflowed, subID
}

func (h *EventHub) makeGlobalUnsub(ctx context.Context, subID uint64) func() {
	var once sync.Once
	unsub := func() {
		once.Do(func() {
			h.mu.Lock()
			if s, exists := h.globalRing.subs[subID]; exists {
				delete(h.globalRing.subs, subID)
				if !s.closed {
					s.closed = true
					close(s.ch)
				}
			}
			h.mu.Unlock()
		})
	}
	if ctx != nil && ctx.Done() != nil {
		stop := context.AfterFunc(ctx, unsub)
		origUnsub := unsub
		unsub = func() {
			stop()
			origUnsub()
		}
	}
	return unsub
}

// SnapshotSeq returns the latest published seq for sessionID (0 if none yet).
func (h *EventHub) SnapshotSeq(sessionID string) uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ring, ok := h.sessions[sessionID]; ok {
		return ring.headSeq
	}
	return 0
}

// RingOldestSeq returns the oldest retained event seq in sessionID's ring (0 if empty).
func (h *EventHub) RingOldestSeq(sessionID string) uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ring, ok := h.sessions[sessionID]; ok {
		return ring.oldestSeq()
	}
	return 0
}

// Subscribe attaches a live event listener for sessionID.
// afterSeq == nil subscribes at live tail only (zero historical replay).
// afterSeq != nil replays buffered events with seq > *afterSeq (including *afterSeq == 0),
// setting overflowed=true when the requested cursor fell behind the ring or exceeds headSeq (daemon restart).
func (h *EventHub) Subscribe(
	ctx context.Context,
	sessionID string,
	afterSeq *uint64,
) (ch <-chan Event, ringOldestSeq uint64, overflowed bool, unsubscribe func()) {
	h.mu.Lock()
	ring := h.getOrCreateRingLocked(sessionID)
	ringOldestSeq = ring.oldestSeq()

	var replay []Event
	if afterSeq != nil {
		cursor := *afterSeq
		switch {
		case cursor > ring.headSeq:
			overflowed = true
		case ringOldestSeq > 1 && cursor < ringOldestSeq-1:
			overflowed = true
		default:
			replay = ring.eventsAfter(cursor)
		}
	}

	bufSize := subscriberLiveBuffer + len(replay)
	subCh := make(chan Event, bufSize)
	for _, ev := range replay {
		subCh <- ev
	}

	h.nextSub++
	subID := h.nextSub
	sub := &subscriber{id: subID, ch: subCh}
	ring.subs[subID] = sub
	h.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			h.mu.Lock()
			if r, ok := h.sessions[sessionID]; ok {
				if s, exists := r.subs[subID]; exists {
					delete(r.subs, subID)
					if !s.closed {
						s.closed = true
						close(s.ch)
					}
				}
			}
			h.mu.Unlock()
		})
	}

	// Tie cleanup to ctx cancellation without spawning a goroutine when ctx is background/never-cancelled.
	if ctx != nil && ctx.Done() != nil {
		stop := context.AfterFunc(ctx, unsub)
		origUnsub := unsub
		unsub = func() {
			stop()
			origUnsub()
		}
	}

	return subCh, ringOldestSeq, overflowed, unsub
}

// DropSession closes all active subscribers and removes sessionID's ring buffer from memory.
func (h *EventHub) DropSession(sessionID string) {
	h.mu.Lock()
	ring, ok := h.sessions[sessionID]
	if ok {
		delete(h.sessions, sessionID)
		for _, sub := range ring.subs {
			if !sub.closed {
				sub.closed = true
				close(sub.ch)
			}
		}
	}
	h.mu.Unlock()
}

func (h *EventHub) getOrCreateRingLocked(sessionID string) *sessionRing {
	if ring, ok := h.sessions[sessionID]; ok {
		return ring
	}
	ring := newSessionRing(h.capacity)
	h.sessions[sessionID] = ring
	return ring
}

func (m *Manager) emitArtifactUpserted(rootSessionID string, dto ArtifactDTO) {
	payload, err := json.Marshal(map[string]any{"artifact": dto})
	if err != nil {
		return
	}
	m.hub.Publish(rootSessionID, Event{
		SessionID: rootSessionID,
		Type:      "artifact.upserted",
		Payload:   payload,
		Timestamp: m.nowFn().UTC(),
	})
}

func (m *Manager) emitArtifactDeleted(rootSessionID, artifactID, relPath string) {
	payload, err := json.Marshal(map[string]any{
		"artifact_id": artifactID,
		"session_id":  rootSessionID,
		"rel_path":    relPath,
	})
	if err != nil {
		return
	}
	m.hub.Publish(rootSessionID, Event{
		SessionID: rootSessionID,
		Type:      "artifact.deleted",
		Payload:   payload,
		Timestamp: m.nowFn().UTC(),
	})
}
