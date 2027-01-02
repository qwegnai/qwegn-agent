package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/automation"
	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func (s *Server) registerAutomationRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/agent/automations", s.handleListAutomations)
	mux.HandleFunc("POST /v1/agent/automations", s.handleCreateAutomation)
	mux.HandleFunc("POST /v1/agent/automations/validate", s.handleValidateAutomation)
	mux.HandleFunc("GET /v1/agent/automations/{id}", s.handleGetAutomation)
	mux.HandleFunc("PATCH /v1/agent/automations/{id}", s.handlePatchAutomation)
	mux.HandleFunc("DELETE /v1/agent/automations/{id}", s.handleDeleteAutomation)
	mux.HandleFunc("POST /v1/agent/automations/{id}/enable", s.handleEnableAutomation)
	mux.HandleFunc("POST /v1/agent/automations/{id}/disable", s.handleDisableAutomation)
	mux.HandleFunc("POST /v1/agent/automations/{id}/dry-run", s.handleDryRunAutomation)
	mux.HandleFunc("POST /v1/agent/automations/{id}/run-now", s.handleRunNowAutomation)
	mux.HandleFunc("POST /v1/agent/automations/{id}/rotate-secret", s.handleRotateWebhookSecret)
	mux.HandleFunc("GET /v1/agent/automations/{id}/runs", s.handleListAutomationRuns)
	mux.HandleFunc("GET /v1/agent/automations/{id}/runs/{run_id}", s.handleGetAutomationRun)
	mux.HandleFunc("POST /v1/agent/automations/{id}/runs/{run_id}/cancel", s.handleCancelAutomationRun)
	mux.HandleFunc("GET /v1/agent/automations/{id}/grants", s.handleListAutomationGrants)
	mux.HandleFunc("POST /v1/agent/automations/{id}/grants/{grant_id}/promote", s.handlePromoteAutomationGrant)
	mux.HandleFunc("DELETE /v1/agent/automations/{id}/grants/{grant_id}", s.handleDeleteAutomationGrant)
	mux.HandleFunc("POST /v1/agent/webhooks/{slug}", s.handleWebhookTrigger)
	mux.HandleFunc("POST /v1/agent/system/wake", s.handleSystemWake)
}

func (s *Server) requireAutomations(w http.ResponseWriter, r *http.Request) bool {
	if s.automations == nil {
		writeAPIError(w, r, http.StatusServiceUnavailable, "server_error", "AUTOMATIONS_UNAVAILABLE", "Automation engine is not enabled.", nil)
		return false
	}
	return true
}

func (s *Server) handleListAutomations(w http.ResponseWriter, r *http.Request) {
	if !s.requireAutomations(w, r) {
		return
	}
	ws := strings.TrimSpace(r.URL.Query().Get("workspace_path"))
	items, err := s.automations.List(r.Context(), ws)
	if err != nil {
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", err.Error(), nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"automations": items,
		"summary":     s.automations.StatusSummary(r.Context()),
	})
}

func (s *Server) handleValidateAutomation(w http.ResponseWriter, r *http.Request) {
	if !s.requireAutomations(w, r) {
		return
	}
	var draft automation.DraftInput
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, false, &draft) {
		return
	}
	writeJSON(w, http.StatusOK, s.automations.Validate(draft))
}

func (s *Server) handleCreateAutomation(w http.ResponseWriter, r *http.Request) {
	if !s.requireAutomations(w, r) {
		return
	}
	var draft automation.DraftInput
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, false, &draft) {
		return
	}
	created, err := s.automations.Create(r.Context(), draft)
	if err != nil {
		s.writeAutomationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"automation": created})
}

func (s *Server) handleGetAutomation(w http.ResponseWriter, r *http.Request) {
	if !s.requireAutomations(w, r) {
		return
	}
	detail, err := s.automations.GetDetail(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeAutomationError(w, r, err)
		return
	}
	resp := map[string]any{
		"automation":     detail.Automation,
		"scheduler":      detail.Scheduler,
		"grants":         detail.Grants,
		"runs":           detail.Runs,
		"next_run_at_ms": detail.NextRunAt,
	}
	if detail.Automation.TriggerType == store.TriggerWebhook {
		if secret, err := s.automations.DeriveWebhookSecret(r.Context(), detail.Automation.ID); err == nil {
			resp["webhook_secret"] = secret
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handlePatchAutomation(w http.ResponseWriter, r *http.Request) {
	if !s.requireAutomations(w, r) {
		return
	}
	var req struct {
		Name                   *string          `json:"name"`
		Description            *string          `json:"description"`
		WorkspacePath          *string          `json:"workspace_path"`
		TriggerType            *string          `json:"trigger_type"`
		TriggerConfigJSON      *string          `json:"trigger_config_json"`
		Prompt                 *string          `json:"prompt"`
		GraphSpec              *json.RawMessage `json:"graph_spec"`
		GraphSpecJSON          *string          `json:"graph_spec_json"`
		SessionMode            *string          `json:"session_mode"`
		PolicyMode             *string          `json:"policy_mode"`
		PreflightScript        *string          `json:"preflight_script"`
		NoAgent                *bool            `json:"no_agent"`
		CheckpointGit          *bool            `json:"checkpoint_git"`
		AllowUnscreenedWebhook *bool            `json:"allow_unscreened_webhook"`
		SecretBindings         []string         `json:"secret_bindings"`
		IdleTimeoutSec         *int             `json:"idle_timeout_sec"`
		RetentionRuns          *int             `json:"retention_runs"`
		MaxRunsPerHour         *int             `json:"max_runs_per_hour"`
		NotifyPolicy           *string          `json:"notify_policy"`
		AllowOnBattery         *bool            `json:"allow_on_battery"`
	}
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, false, &req) {
		return
	}
	patch := store.AutomationPatch{
		Name:                   req.Name,
		Description:            req.Description,
		WorkspacePath:          req.WorkspacePath,
		TriggerConfigJSON:      req.TriggerConfigJSON,
		Prompt:                 req.Prompt,
		SessionMode:            req.SessionMode,
		PreflightScript:        req.PreflightScript,
		NoAgent:                req.NoAgent,
		CheckpointGit:          req.CheckpointGit,
		AllowUnscreenedWebhook: req.AllowUnscreenedWebhook,
		IdleTimeoutSec:         req.IdleTimeoutSec,
		RetentionRuns:          req.RetentionRuns,
		MaxRunsPerHour:         req.MaxRunsPerHour,
		NotifyPolicy:           req.NotifyPolicy,
		AllowOnBattery:         req.AllowOnBattery,
	}
	if req.GraphSpec != nil {
		raw := strings.TrimSpace(string(*req.GraphSpec))
		if raw == "null" {
			raw = ""
		}
		patch.GraphSpecJSON = &raw
	} else if req.GraphSpecJSON != nil {
		patch.GraphSpecJSON = req.GraphSpecJSON
	}
	if req.TriggerType != nil {
		tt := store.AutomationTriggerType(strings.ToLower(strings.TrimSpace(*req.TriggerType)))
		patch.TriggerType = &tt
	}
	if req.PolicyMode != nil {
		pm := config.ApprovalMode(strings.TrimSpace(*req.PolicyMode))
		if pm != config.ModeReadOnly && pm != config.ModeSandboxAuto {
			writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", "policy_mode must be read-only or sandbox-auto.", nil)
			return
		}
		patch.PolicyMode = &pm
	}
	if req.SecretBindings != nil {
		raw, err := json.Marshal(req.SecretBindings)
		if err != nil {
			writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", "invalid secret_bindings.", nil)
			return
		}
		s := string(raw)
		patch.SecretBindingsJSON = &s
	}
	updated, autoDisabled, err := s.automations.Update(r.Context(), r.PathValue("id"), patch)
	if err != nil {
		s.writeAutomationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"automation": updated, "auto_disabled": autoDisabled})
}

func (s *Server) handleDeleteAutomation(w http.ResponseWriter, r *http.Request) {
	if !s.requireAutomations(w, r) {
		return
	}
	id := r.PathValue("id")
	if err := s.automations.Delete(r.Context(), id); err != nil {
		s.writeAutomationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func (s *Server) handleEnableAutomation(w http.ResponseWriter, r *http.Request) {
	if !s.requireAutomations(w, r) {
		return
	}
	var req struct {
		ExpectedSpecSHA256 string `json:"expected_spec_sha256"`
	}
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, true, &req) {
		return
	}
	enabled, err := s.automations.Enable(r.Context(), r.PathValue("id"), strings.TrimSpace(req.ExpectedSpecSHA256))
	if err != nil {
		s.writeAutomationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"automation": enabled})
}

func (s *Server) handleDisableAutomation(w http.ResponseWriter, r *http.Request) {
	if !s.requireAutomations(w, r) {
		return
	}
	disabled, err := s.automations.Disable(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeAutomationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"automation": disabled})
}

func (s *Server) handleDryRunAutomation(w http.ResponseWriter, r *http.Request) {
	if !s.requireAutomations(w, r) {
		return
	}
	res, err := s.automations.StartDryRun(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeAutomationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, res)
}

func (s *Server) handleRunNowAutomation(w http.ResponseWriter, r *http.Request) {
	if !s.requireAutomations(w, r) {
		return
	}
	run, err := s.automations.RunNow(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeAutomationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"run": run})
}

func (s *Server) handleRotateWebhookSecret(w http.ResponseWriter, r *http.Request) {
	if !s.requireAutomations(w, r) {
		return
	}
	secret, gen, err := s.automations.RotateWebhookSecret(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeAutomationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"webhook_secret": secret, "webhook_secret_gen": gen})
}

func (s *Server) handleListAutomationRuns(w http.ResponseWriter, r *http.Request) {
	if !s.requireAutomations(w, r) {
		return
	}
	limit := 25
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	runs, err := s.automations.ListRuns(r.Context(), r.PathValue("id"), limit)
	if err != nil {
		s.writeAutomationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

func (s *Server) handleGetAutomationRun(w http.ResponseWriter, r *http.Request) {
	if !s.requireAutomations(w, r) {
		return
	}
	detail, err := s.automations.GetRunDetail(r.Context(), r.PathValue("run_id"))
	if err != nil {
		s.writeAutomationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) handleCancelAutomationRun(w http.ResponseWriter, r *http.Request) {
	if !s.requireAutomations(w, r) {
		return
	}
	if err := s.automations.CancelRun(r.Context(), r.PathValue("id"), r.PathValue("run_id")); err != nil {
		s.writeAutomationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cancelled": true})
}

func (s *Server) handleListAutomationGrants(w http.ResponseWriter, r *http.Request) {
	if !s.requireAutomations(w, r) {
		return
	}
	grants, err := s.automations.ListGrants(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeAutomationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"grants": grants})
}

func (s *Server) handlePromoteAutomationGrant(w http.ResponseWriter, r *http.Request) {
	if !s.requireAutomations(w, r) {
		return
	}
	if err := s.automations.PromoteGrant(r.Context(), r.PathValue("id"), r.PathValue("grant_id")); err != nil {
		s.writeAutomationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"promoted": true})
}

func (s *Server) handleDeleteAutomationGrant(w http.ResponseWriter, r *http.Request) {
	if !s.requireAutomations(w, r) {
		return
	}
	if err := s.automations.DeleteGrant(r.Context(), r.PathValue("id"), r.PathValue("grant_id")); err != nil {
		s.writeAutomationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) handleWebhookTrigger(w http.ResponseWriter, r *http.Request) {
	if !s.requireAutomations(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, automation.MaxWebhookPayloadBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeAPIError(w, r, http.StatusRequestEntityTooLarge, "invalid_request_error", "PAYLOAD_TOO_LARGE", "Webhook payload exceeds 64 KiB.", nil)
		return
	}
	headers := make(map[string]string)
	for k, vals := range r.Header {
		if len(vals) > 0 {
			headers[strings.ToLower(k)] = vals[0]
		}
	}
	res, err := s.automations.HandleWebhook(r.Context(), automation.WebhookRequest{
		Slug:      r.PathValue("slug"),
		Timestamp: r.Header.Get("X-Qwegn-Timestamp"),
		Signature: r.Header.Get("X-Qwegn-Signature-256"),
		Headers:   headers,
		Body:      body,
	})
	if err != nil {
		s.writeAutomationError(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, res)
}

func (s *Server) handleSystemWake(w http.ResponseWriter, r *http.Request) {
	if !s.requireAutomations(w, r) {
		return
	}
	var req struct {
		LowPower *bool `json:"low_power"`
	}
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, true, &req) {
		return
	}
	if req.LowPower != nil {
		s.automations.UpdatePowerState(*req.LowPower)
	}
	s.automations.NotifySystemWake()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "summary": s.automations.StatusSummary(r.Context())})
}

func (s *Server) writeAutomationError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeAPIError(w, r, http.StatusNotFound, "not_found_error", "NOT_FOUND", err.Error(), nil)
	case errors.Is(err, store.ErrAutomationSpecChanged), errors.Is(err, store.ErrConflict), errors.Is(err, automation.ErrWorkspaceBusy):
		writeAPIError(w, r, http.StatusConflict, "conflict_error", "CONFLICT", err.Error(), nil)
	case errors.Is(err, automation.ErrWebhookAuth):
		writeAPIError(w, r, http.StatusUnauthorized, "authentication_error", "WEBHOOK_UNAUTHORIZED", err.Error(), nil)
	case errors.Is(err, automation.ErrWebhookRateLimited), errors.Is(err, store.ErrAutomationRateLimited):
		w.Header().Set("Retry-After", "60")
		writeAPIError(w, r, http.StatusTooManyRequests, "rate_limit_error", "RATE_LIMITED", err.Error(), nil)
	case errors.Is(err, automation.ErrInvalidAutomation), errors.Is(err, automation.ErrEnabledEditForbidden):
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", err.Error(), nil)
	default:
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "INTERNAL_ERROR", err.Error(), nil)
	}
}
