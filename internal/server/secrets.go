package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/vault"
)

const maxSecretBodyBytes = 64 * 1024

func (s *Server) registerSecretRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/agent/secrets", s.handleListSecrets)
	mux.HandleFunc("POST /v1/agent/secrets", s.handleCreateSecret)
	mux.HandleFunc("POST /v1/agent/secrets/{id}/rotate", s.handleRotateSecret)
	mux.HandleFunc("PATCH /v1/agent/secrets/{id}", s.handlePatchSecret)
	mux.HandleFunc("DELETE /v1/agent/secrets/{id}", s.handleDeleteSecret)
	mux.HandleFunc("GET /v1/agent/secrets/{id}/audit", s.handleListSecretAudit)
	mux.HandleFunc("POST /v1/agent/sessions/{id}/secret-requests/{reqId}", s.handleResolveSecretRequest)
}

func (s *Server) requireVault(w http.ResponseWriter, r *http.Request) bool {
	if s.vault == nil {
		writeAPIError(w, r, http.StatusServiceUnavailable, "server_error", "VAULT_UNAVAILABLE", "Secrets Vault is not configured.", nil)
		return false
	}
	return true
}

func decodeSecretBodyNoLog(w http.ResponseWriter, r *http.Request, dst any) bool {
	defer func() { _ = r.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxSecretBodyBytes+1))
	defer clear(raw)
	if err != nil {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_SECRET", "Failed to read request body.", nil)
		return false
	}
	if len(raw) > maxSecretBodyBytes {
		writeAPIError(w, r, http.StatusRequestEntityTooLarge, "invalid_request_error", "PAYLOAD_TOO_LARGE", "Request body exceeds 64 KiB.", nil)
		return false
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_SECRET", "Malformed JSON payload.", nil)
		return false
	}
	return true
}

func (s *Server) writeVaultError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, vault.ErrVaultLocked):
		writeAPIError(w, r, http.StatusServiceUnavailable, "server_error", "VAULT_LOCKED", err.Error(), nil)
	case errors.Is(err, vault.ErrSecretKeyReserved):
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "SECRET_KEY_RESERVED", err.Error(), nil)
	case errors.Is(err, vault.ErrInvalidSecret), errors.Is(err, vault.ErrPayloadTooLarge):
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_SECRET", err.Error(), nil)
	case errors.Is(err, store.ErrConflict):
		writeAPIError(w, r, http.StatusConflict, "conflict_error", "SECRET_EXISTS", "A secret with this name already exists.", nil)
	case errors.Is(err, store.ErrNotFound):
		writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SECRET_NOT_FOUND", "Secret not found.", nil)
	default:
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "VAULT_ERROR", "Secrets Vault operation failed.", nil)
	}
}

func (s *Server) handleListSecrets(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requireVault(w, r) {
		return
	}
	sessionID := strings.TrimSpace(r.URL.Query().Get("session_id"))
	items, err := s.vault.ListMetadataForSession(r.Context(), sessionID)
	if err != nil {
		s.writeVaultError(w, r, err)
		return
	}
	if items == nil {
		items = []vault.SecretMetadata{}
	}
	st := s.vault.Status()
	writeJSON(w, http.StatusOK, map[string]any{
		"backend":       string(st.Backend),
		"locked":        st.Locked,
		"status_reason": st.StatusReason,
		"secrets":       items,
	})
}

func (s *Server) handleCreateSecret(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requireVault(w, r) {
		return
	}
	var req vault.CreateInput
	if !decodeSecretBodyNoLog(w, r, &req) {
		return
	}
	actorKind, actorID := "user", "webui"
	if strings.TrimSpace(req.Scope) == "session" {
		sid := strings.TrimSpace(req.SessionID)
		if sid == "" {
			writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_SECRET", "session scope requires session_id.", nil)
			return
		}
		if _, err := s.store.GetSession(r.Context(), sid); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SESSION_NOT_FOUND", "Session not found.", nil)
				return
			}
			writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to verify session.", nil)
			return
		}
		req.SessionID = sid
		actorKind, actorID = "session", sid
	}
	meta, err := s.vault.Create(r.Context(), req, actorKind, actorID)
	req.Value = ""
	if err != nil {
		s.writeVaultError(w, r, err)
		return
	}
	if meta.Scope == "session" && meta.SessionID != "" && s.loop != nil {
		s.loop.GrantSessionSecret(meta.SessionID, meta.Name)
	}
	writeJSON(w, http.StatusCreated, meta)
}

func (s *Server) handleRotateSecret(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requireVault(w, r) {
		return
	}
	var req struct {
		Value string `json:"value"`
	}
	if !decodeSecretBodyNoLog(w, r, &req) {
		return
	}
	meta, err := s.vault.Rotate(r.Context(), r.PathValue("id"), req.Value, "user", "webui")
	req.Value = ""
	if err != nil {
		s.writeVaultError(w, r, err)
		return
	}
	// Never return an "unchanged" oracle comparing old vs new values.
	writeJSON(w, http.StatusOK, map[string]any{"secret": meta})
}

func (s *Server) handlePatchSecret(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requireVault(w, r) {
		return
	}
	var patch vault.MetaPatch
	if !decodeSecretBodyNoLog(w, r, &patch) {
		return
	}
	meta, affected, err := s.vault.UpdateMeta(r.Context(), r.PathValue("id"), patch, "user", "webui")
	if err != nil {
		s.writeVaultError(w, r, err)
		return
	}
	resp := struct {
		vault.SecretMetadata
		DisabledAutomations []string `json:"disabled_automations,omitempty"`
	}{
		SecretMetadata:      meta,
		DisabledAutomations: affected,
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDeleteSecret(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requireVault(w, r) {
		return
	}
	if _, err := s.vault.Delete(r.Context(), r.PathValue("id"), "user", "webui"); err != nil {
		s.writeVaultError(w, r, err)
		return
	}
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListSecretAudit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requireVault(w, r) {
		return
	}
	entries, err := s.vault.ListAudit(r.Context(), r.PathValue("id"), 50)
	if err != nil {
		s.writeVaultError(w, r, err)
		return
	}
	if entries == nil {
		entries = []vault.AuditEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

func (s *Server) handleResolveSecretRequest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var req loop.SecretRequestResolution
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, false, &req) {
		return
	}
	sessionID := r.PathValue("id")
	reqID := r.PathValue("reqId")
	resolved, err := s.loop.ResolveSecretRequest(r.Context(), sessionID, reqID, req)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SECRET_REQUEST_NOT_FOUND", "Secret request not found for this session.", nil)
		case errors.Is(err, loop.ErrSecretRequestExpired):
			writeAPIError(w, r, http.StatusConflict, "conflict_error", "SECRET_REQUEST_EXPIRED", err.Error(), nil)
		case errors.Is(err, loop.ErrSecretRequestAlreadyResolved):
			writeAPIError(w, r, http.StatusConflict, "conflict_error", "SECRET_REQUEST_RESOLVED", err.Error(), nil)
		case errors.Is(err, loop.ErrInvalidSecretResolution):
			writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", err.Error(), nil)
		default:
			writeAPIError(w, r, http.StatusInternalServerError, "server_error", "VAULT_ERROR", "Failed to resolve secret request.", nil)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": string(resolved.Status)})
}
