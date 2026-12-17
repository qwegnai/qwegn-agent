package server

import (
	"context"
	"errors"
	"net/http"

	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

type queueController interface {
	ListQueue(sessionID string) []loop.QueuedMessage
	EnqueueMessage(ctx context.Context, sessionID, content string, mode loop.QueuedMessageMode, refs []loop.ContextRef) (loop.QueuedMessage, error)
	UpdateQueuedMessage(sessionID, itemID string, content *string, mode *loop.QueuedMessageMode) (loop.QueuedMessage, error)
	DeleteQueuedMessage(sessionID, itemID string) error
}

func (s *Server) sessionQueueDTO(sessionID string) []loop.QueuedMessage {
	if qc, ok := s.loop.(queueController); ok {
		if items := qc.ListQueue(sessionID); len(items) > 0 {
			return items
		}
	}
	return []loop.QueuedMessage{}
}

func (s *Server) handleListQueue(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetSession(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SESSION_NOT_FOUND", "Session not found.", nil)
			return
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to load session.", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"queue": s.sessionQueueDTO(id)})
}

func (s *Server) handleEnqueueMessage(w http.ResponseWriter, r *http.Request) {
	qc, ok := s.loop.(queueController)
	if !ok {
		writeAPIError(w, r, http.StatusNotImplemented, "server_error", "QUEUE_UNAVAILABLE", "Queue controller unavailable.", nil)
		return
	}
	id := r.PathValue("id")
	var req struct {
		Content     string                 `json:"content"`
		Mode        loop.QueuedMessageMode `json:"mode"`
		ContextRefs []loop.ContextRef      `json:"context_refs"`
	}
	if !decodeStrictJSON(w, r, largeMaxBodyBytes, false, &req) {
		return
	}

	item, err := qc.EnqueueMessage(r.Context(), id, req.Content, req.Mode, req.ContextRefs)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SESSION_NOT_FOUND", "Session not found.", nil)
		case errors.Is(err, loop.ErrInvalidTurnInput):
			writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", err.Error(), nil)
		case errors.Is(err, loop.ErrQueueFull):
			writeAPIError(w, r, http.StatusConflict, "conflict_error", "QUEUE_FULL", err.Error(), nil)
		default:
			writeAPIError(w, r, http.StatusInternalServerError, "server_error", "QUEUE_ERROR", "Failed to enqueue message.", nil)
		}
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"item":  item,
		"queue": s.sessionQueueDTO(id),
	})
}

func (s *Server) handleUpdateQueuedMessage(w http.ResponseWriter, r *http.Request) {
	qc, ok := s.loop.(queueController)
	if !ok {
		writeAPIError(w, r, http.StatusNotImplemented, "server_error", "QUEUE_UNAVAILABLE", "Queue controller unavailable.", nil)
		return
	}
	id := r.PathValue("id")
	itemID := r.PathValue("itemId")
	var req struct {
		Content *string                 `json:"content"`
		Mode    *loop.QueuedMessageMode `json:"mode"`
	}
	if !decodeStrictJSON(w, r, largeMaxBodyBytes, false, &req) {
		return
	}

	item, err := qc.UpdateQueuedMessage(id, itemID, req.Content, req.Mode)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "QUEUE_ITEM_NOT_FOUND", "Queued message not found.", nil)
		case errors.Is(err, loop.ErrInvalidTurnInput):
			writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", err.Error(), nil)
		default:
			writeAPIError(w, r, http.StatusInternalServerError, "server_error", "QUEUE_ERROR", "Failed to update queued message.", nil)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"item":  item,
		"queue": s.sessionQueueDTO(id),
	})
}

func (s *Server) handleDeleteQueuedMessage(w http.ResponseWriter, r *http.Request) {
	qc, ok := s.loop.(queueController)
	if !ok {
		writeAPIError(w, r, http.StatusNotImplemented, "server_error", "QUEUE_UNAVAILABLE", "Queue controller unavailable.", nil)
		return
	}
	id := r.PathValue("id")
	itemID := r.PathValue("itemId")
	if err := qc.DeleteQueuedMessage(id, itemID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "QUEUE_ITEM_NOT_FOUND", "Queued message not found.", nil)
			return
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "QUEUE_ERROR", "Failed to delete queued message.", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted": true,
		"item_id": itemID,
		"queue":   s.sessionQueueDTO(id),
	})
}
