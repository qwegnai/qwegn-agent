package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

const defaultSSEKeepaliveInterval = 15 * time.Second

func (s *Server) handleSessionEvents(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	if _, err := s.store.GetSession(r.Context(), sessionID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SESSION_NOT_FOUND", "Session not found.", nil)
			return
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to load session.", nil)
		return
	}

	if !s.tryAcquireSSESlot() {
		w.Header().Set("Retry-After", "2")
		writeAPIError(w, r, http.StatusTooManyRequests, "rate_limit_error", "SSE_QUOTA_EXCEEDED", "Maximum concurrent agent event streams reached.", nil)
		return
	}
	defer s.releaseSSESlot()

	afterPtr, err := parseSSECursor(r)
	if err != nil {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", err.Error(), nil)
		return
	}

	// Capture headSeq right before Subscribe to distinguish daemon_restarted vs ring_overflow.
	headBeforeSub := s.loop.SnapshotSeq(sessionID)
	evCh, _, overflowed, unsub := s.loop.Subscribe(r.Context(), sessionID, afterPtr)
	defer unsub()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	_ = rc.Flush()

	if overflowed && afterPtr != nil {
		if !s.writeSyncRequiredFrame(w, rc, sessionID, *afterPtr, headBeforeSub) {
			return
		}
	}
	s.streamSSELoop(w, r, rc, evCh)
}

func (s *Server) writeSyncRequiredFrame(
	w http.ResponseWriter,
	rc *http.ResponseController,
	sessionID string,
	afterSeq, headBeforeSub uint64,
) bool {
	reason := "ring_overflow"
	if afterSeq > headBeforeSub {
		reason = "daemon_restarted"
	}
	syncData, _ := json.Marshal(map[string]any{
		"reason":      reason,
		"current_seq": s.loop.SnapshotSeq(sessionID),
		"session_id":  sessionID,
		"ts":          loop.FormatTime(s.nowFn().UTC()),
	})
	if _, err := fmt.Fprintf(w, "event: sync.required\ndata: %s\n\n", syncData); err != nil {
		return false
	}
	_ = rc.Flush()
	return true
}

func (s *Server) streamSSELoop(
	w http.ResponseWriter,
	r *http.Request,
	rc *http.ResponseController,
	evCh <-chan loop.Event,
) {
	keepalive := s.sseKeepalive
	if keepalive <= 0 {
		keepalive = defaultSSEKeepaliveInterval
	}
	ticker := time.NewTicker(keepalive)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.shutdownCh:
			return
		case <-ticker.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			_ = rc.Flush()
		case ev, ok := <-evCh:
			if !ok {
				return
			}
			wireData, err := ev.MarshalWireData()
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Type, wireData); err != nil {
				return
			}
			_ = rc.Flush()
		}
	}
}

// parseSSECursor enforces Spec 02 §1.5 precedence:
// 1. Valid Last-Event-ID header wins over ?after=.
// 2. Valid ?after=<uint64> (including explicit 0).
// 3. Neither present => nil (live tail only).
func parseSSECursor(r *http.Request) (*uint64, error) {
	if rawHeader := strings.TrimSpace(r.Header.Get("Last-Event-ID")); rawHeader != "" {
		v, err := strconv.ParseUint(rawHeader, 10, 64)
		if err != nil {
			return nil, errors.New("invalid Last-Event-ID header")
		}
		return &v, nil
	}
	if r.URL.Query().Has("after") {
		rawQuery := strings.TrimSpace(r.URL.Query().Get("after"))
		v, err := strconv.ParseUint(rawQuery, 10, 64)
		if err != nil {
			return nil, errors.New("invalid after query parameter")
		}
		return &v, nil
	}
	return nil, nil
}

func (s *Server) tryAcquireSSESlot() bool {
	maxConns := int64(s.listen.MaxSSEConns)
	if maxConns <= 0 {
		maxConns = defaultMaxSSEConns
	}
	for {
		cur := s.activeSSE.Load()
		if cur >= maxConns {
			return false
		}
		if s.activeSSE.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

func (s *Server) releaseSSESlot() {
	s.activeSSE.Add(-1)
}

func (s *Server) handleGlobalEvents(w http.ResponseWriter, r *http.Request) {
	if !s.tryAcquireGlobalSSESlot() {
		w.Header().Set("Retry-After", "2")
		writeAPIError(w, r, http.StatusTooManyRequests, "rate_limit_error", "SSE_QUOTA_EXCEEDED", "Maximum concurrent global event streams reached.", nil)
		return
	}
	defer s.releaseGlobalSSESlot()

	afterPtr, err := parseSSECursor(r)
	if err != nil {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", err.Error(), nil)
		return
	}

	headBeforeSub := s.loop.GlobalSnapshotSeq()
	evCh, _, overflowed, unsub := s.loop.SubscribeGlobal(r.Context(), afterPtr)
	defer unsub()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	_ = rc.Flush()

	if overflowed && afterPtr != nil {
		if !s.writeGlobalSyncRequiredFrame(w, rc, *afterPtr, headBeforeSub) {
			return
		}
	}
	s.streamSSELoop(w, r, rc, evCh)
}

func (s *Server) writeGlobalSyncRequiredFrame(
	w http.ResponseWriter,
	rc *http.ResponseController,
	afterSeq, headBeforeSub uint64,
) bool {
	reason := "ring_overflow"
	if afterSeq > headBeforeSub {
		reason = "daemon_restarted"
	}
	syncData, _ := json.Marshal(map[string]any{
		"reason":      reason,
		"current_seq": s.loop.GlobalSnapshotSeq(),
		"ts":          loop.FormatTime(s.nowFn().UTC()),
	})
	if _, err := fmt.Fprintf(w, "event: sync.required\ndata: %s\n\n", syncData); err != nil {
		return false
	}
	_ = rc.Flush()
	return true
}

func (s *Server) tryAcquireGlobalSSESlot() bool {
	for {
		cur := s.activeGlobalSSE.Load()
		if cur >= defaultMaxGlobalSSEConns {
			return false
		}
		if s.activeGlobalSSE.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

func (s *Server) releaseGlobalSSESlot() {
	s.activeGlobalSSE.Add(-1)
}
