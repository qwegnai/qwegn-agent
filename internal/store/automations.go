package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

type executableSpecPayload struct {
	WorkspacePath          string                  `json:"workspace_path"`
	TriggerType            string                  `json:"trigger_type"`
	TriggerConfigJSON      string                  `json:"trigger_config_json"`
	Prompt                 string                  `json:"prompt"`
	GraphSpecJSON          string                  `json:"graph_spec_json,omitempty"`
	SessionMode            string                  `json:"session_mode"`
	PolicyMode             string                  `json:"policy_mode"`
	PreflightScript        string                  `json:"preflight_script"`
	NoAgent                bool                    `json:"no_agent"`
	CheckpointGit          bool                    `json:"checkpoint_git"`
	AllowUnscreenedWebhook bool                    `json:"allow_unscreened_webhook"`
	MaxSteps               int                     `json:"max_steps"`
	MaxTokensIn            int                     `json:"max_tokens_in"`
	MaxTokensOut           int                     `json:"max_tokens_out"`
	MaxAttempts            int                     `json:"max_attempts"`
	SecretBindings         []SecretBindingSnapshot `json:"secret_bindings,omitempty"`
}

// ComputeAutomationSpecHash computes a deterministic SHA-256 over executable automation fields,
// including canonical sorted/deduped secret binding snapshots.
func ComputeAutomationSpecHash(a Automation) string {
	canonicalCfg := strings.TrimSpace(a.TriggerConfigJSON)
	if canonicalCfg == "" {
		canonicalCfg = "{}"
	}
	var obj any
	if err := json.Unmarshal([]byte(canonicalCfg), &obj); err == nil {
		if norm, err := json.Marshal(obj); err == nil {
			canonicalCfg = string(norm)
		}
	}
	snaps := canonicalSecretSnapshots(a.SecretBindingsSnapshot, a.SecretBindingsJSON)
	payload := executableSpecPayload{
		WorkspacePath:          a.WorkspacePath,
		TriggerType:            string(a.TriggerType),
		TriggerConfigJSON:      canonicalCfg,
		Prompt:                 a.Prompt,
		GraphSpecJSON:          canonicalizeGraphSpecJSON(a.GraphSpecJSON),
		SessionMode:            a.SessionMode,
		PolicyMode:             string(a.PolicyMode),
		PreflightScript:        a.PreflightScript,
		NoAgent:                a.NoAgent,
		CheckpointGit:          a.CheckpointGit,
		AllowUnscreenedWebhook: a.AllowUnscreenedWebhook,
		MaxSteps:               a.MaxSteps,
		MaxTokensIn:            a.MaxTokensIn,
		MaxTokensOut:           a.MaxTokensOut,
		MaxAttempts:            a.MaxAttempts,
		SecretBindings:         snaps,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func canonicalSecretSnapshots(snaps []SecretBindingSnapshot, rawJSON string) []SecretBindingSnapshot {
	if len(snaps) == 0 {
		names := parseStringSliceJSON(rawJSON)
		if len(names) == 0 {
			return nil
		}
		snaps = make([]SecretBindingSnapshot, 0, len(names))
		for _, n := range names {
			snaps = append(snaps, SecretBindingSnapshot{Name: n})
		}
	}
	byName := make(map[string]SecretBindingSnapshot, len(snaps))
	for _, s := range snaps {
		name := strings.TrimSpace(s.Name)
		if name == "" {
			continue
		}
		hosts := slices.Clone(s.AllowedHosts)
		slices.Sort(hosts)
		hosts = slices.Compact(hosts)
		bins := slices.Clone(s.AllowedBins)
		slices.Sort(bins)
		bins = slices.Compact(bins)
		byName[name] = SecretBindingSnapshot{
			Name:         name,
			SecretID:     s.SecretID,
			ExposureMode: s.ExposureMode,
			AllowedHosts: hosts,
			AllowedBins:  bins,
		}
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	slices.Sort(names)
	out := make([]SecretBindingSnapshot, 0, len(names))
	for _, n := range names {
		out = append(out, byName[n])
	}
	return out
}

func canonicalizeGraphSpecJSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var obj any
	if err := json.Unmarshal([]byte(trimmed), &obj); err == nil {
		if norm, err := json.Marshal(obj); err == nil {
			return string(norm)
		}
	}
	return trimmed
}

func canonicalizeBindingsJSON(raw string) string {
	names := parseStringSliceJSON(raw)
	if len(names) == 0 {
		return "[]"
	}
	seen := make(map[string]struct{}, len(names))
	uniq := make([]string, 0, len(names))
	for _, n := range names {
		trimmed := strings.TrimSpace(n)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		uniq = append(uniq, trimmed)
	}
	slices.Sort(uniq)
	b, _ := json.Marshal(uniq)
	return string(b)
}

func normalizeAutomationDefaults(a *Automation, now time.Time) {
	if a.ID == "" {
		a.ID = NewID()
	}
	a.Enabled = false // Automations are always created disabled.
	a.ExecutionScope = "sandbox"
	if a.TriggerConfigJSON == "" {
		a.TriggerConfigJSON = "{}"
	}
	a.SecretBindingsJSON = canonicalizeBindingsJSON(a.SecretBindingsJSON)
	a.GraphSpecJSON = canonicalizeGraphSpecJSON(a.GraphSpecJSON)
	if a.SessionMode == "" {
		a.SessionMode = "ephemeral"
	}
	if a.PolicyMode != config.ModeReadOnly && a.PolicyMode != config.ModeSandboxAuto {
		a.PolicyMode = config.ModeSandboxAuto
	}
	if a.IdleTimeoutSec < 0 {
		a.IdleTimeoutSec = 600
	}
	if a.RetentionRuns <= 0 {
		a.RetentionRuns = 20
	}
	if a.MaxRunsPerHour <= 0 {
		a.MaxRunsPerHour = 12
	}
	if a.NotifyPolicy == "" {
		a.NotifyPolicy = "always"
	}
	if a.Revision <= 0 {
		a.Revision = 1
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = now
	}
	if a.UpdatedAt.IsZero() {
		a.UpdatedAt = a.CreatedAt
	}
	a.SpecSHA256 = ComputeAutomationSpecHash(*a)
}

// CreateAutomation inserts a disabled automation and optional paused scheduler_jobs row atomically.
func (s *Store) CreateAutomation(ctx context.Context, a Automation, sched *SchedulerJob) (Automation, error) {
	normalizeAutomationDefaults(&a, s.nowFn().UTC())
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		a.SecretBindingsSnapshot = loadSecretSnapshotsTx(ctx, tx, a.SecretBindingsJSON)
		a.SpecSHA256 = ComputeAutomationSpecHash(a)
		if _, err := tx.ExecContext(ctx, `
INSERT INTO automations (
  id, name, description, enabled, project_id, workspace_path, trigger_type, trigger_config_json,
  prompt, session_mode, reuse_session_id, policy_mode, execution_scope, model_id, reasoning_effort,
  preflight_script, no_agent, checkpoint_git, allow_unscreened_webhook, secret_bindings_json,
  idle_timeout_sec, retention_runs, max_runs_per_hour, notify_policy, allow_on_battery, webhook_slug,
  webhook_secret_gen, spec_sha256, consecutive_failures, auto_paused_reason, revision,
  created_at, updated_at, max_steps, max_tokens_in, max_tokens_out, max_attempts, graph_spec_json
) VALUES (?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?, 'sandbox', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, NULL, ?, ?, ?, ?, ?, ?, ?, ?)`,
			a.ID, a.Name, a.Description, a.ProjectID, a.WorkspacePath, string(a.TriggerType), a.TriggerConfigJSON,
			a.Prompt, a.SessionMode, a.ReuseSessionID, string(a.PolicyMode), a.ModelID, a.ReasoningEffort,
			a.PreflightScript, boolToInt(a.NoAgent), boolToInt(a.CheckpointGit), boolToInt(a.AllowUnscreenedWebhook),
			a.SecretBindingsJSON, a.IdleTimeoutSec, a.RetentionRuns, a.MaxRunsPerHour, a.NotifyPolicy, boolToInt(a.AllowOnBattery),
			a.WebhookSlug, a.WebhookSecretGen, a.SpecSHA256, a.Revision,
			a.CreatedAt.UnixMilli(), a.UpdatedAt.UnixMilli(),
			a.MaxSteps, a.MaxTokensIn, a.MaxTokensOut, a.MaxAttempts, a.GraphSpecJSON,
		); err != nil {
			if isSQLiteUniqueConstraint(err) {
				return fmt.Errorf("%w: automation name or webhook slug already exists", ErrConflict)
			}
			return fmt.Errorf("store: insert automation: %w", err)
		}
		if sched != nil {
			sj := *sched
			sj.AutomationID = a.ID
			sj.State = "paused"
			sj.NextRunAtMS = nil
			if sj.Timezone == "" {
				sj.Timezone = "UTC"
			}
			if sj.MisfirePolicy == "" {
				sj.MisfirePolicy = "run_once"
			}
			if err := upsertSchedulerJobTx(ctx, tx, sj); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Automation{}, err
	}
	return a, nil
}

// GetAutomation loads one non-deleted automation by ID.
func (s *Store) GetAutomation(ctx context.Context, id string) (Automation, error) {
	row := s.db.QueryRowContext(ctx, automationSelectSQL+" WHERE id = ? AND deleted_at IS NULL", id)
	a, err := scanAutomation(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Automation{}, ErrNotFound
		}
		return Automation{}, fmt.Errorf("store: get automation %s: %w", id, err)
	}
	return a, nil
}

// GetAutomationByWebhookSlug loads one non-deleted automation by webhook_slug.
func (s *Store) GetAutomationByWebhookSlug(ctx context.Context, slug string) (Automation, error) {
	row := s.db.QueryRowContext(ctx, automationSelectSQL+" WHERE webhook_slug = ? AND deleted_at IS NULL", slug)
	a, err := scanAutomation(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Automation{}, ErrNotFound
		}
		return Automation{}, fmt.Errorf("store: get automation by slug %s: %w", slug, err)
	}
	return a, nil
}

// ListAutomations returns non-deleted automations optionally filtered by workspacePath.
func (s *Store) ListAutomations(ctx context.Context, workspacePath string) ([]Automation, error) {
	query := automationSelectSQL + " WHERE deleted_at IS NULL"
	var args []any
	if strings.TrimSpace(workspacePath) != "" {
		query += " AND workspace_path = ?"
		args = append(args, workspacePath)
	}
	query += " ORDER BY updated_at DESC, id DESC"
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list automations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]Automation, 0)
	for rows.Next() {
		a, err := scanAutomation(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan automation: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// UpdateAutomation applies patch atomically. Any change to executable fields recomputes
// spec_sha256, disables the automation, and pauses scheduler_jobs.
func (s *Store) UpdateAutomation(ctx context.Context, id string, patch AutomationPatch, sched *SchedulerJob) (Automation, bool, error) {
	var (
		updated  Automation
		disarmed bool
	)
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		curr, err := scanAutomation(tx.QueryRowContext(ctx, automationSelectSQL+" WHERE id = ? AND deleted_at IS NULL", id))
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("store: load automation for update: %w", err)
		}
		prevHash := curr.SpecSHA256
		applyAutomationPatch(&curr, patch)
		curr.ExecutionScope = "sandbox"
		curr.SecretBindingsJSON = canonicalizeBindingsJSON(curr.SecretBindingsJSON)
		curr.SecretBindingsSnapshot = loadSecretSnapshotsTx(ctx, tx, curr.SecretBindingsJSON)
		curr.SpecSHA256 = ComputeAutomationSpecHash(curr)
		curr.UpdatedAt = s.nowFn().UTC()
		if curr.SpecSHA256 != prevHash {
			curr.Enabled = false
			curr.AutoPausedReason = nil
			curr.Revision++
			disarmed = true
		}
		if err := updateAutomationRowTx(ctx, tx, curr); err != nil {
			return err
		}
		if sched != nil {
			sj := *sched
			sj.AutomationID = curr.ID
			if disarmed || !curr.Enabled {
				sj.State = "paused"
				sj.NextRunAtMS = nil
			}
			if err := upsertSchedulerJobTx(ctx, tx, sj); err != nil {
				return err
			}
		} else if disarmed {
			if err := pauseSchedulerJobTx(ctx, tx, curr.ID); err != nil {
				return err
			}
		}
		updated = curr
		return nil
	})
	if err != nil {
		return Automation{}, false, err
	}
	return updated, disarmed, nil
}

func applyAutomationPatch(a *Automation, p AutomationPatch) {
	applyAutomationMetaPatch(a, p)
	applyAutomationExecPatch(a, p)
	applyAutomationRuntimePatch(a, p)
}

func applyAutomationMetaPatch(a *Automation, p AutomationPatch) {
	if p.Name != nil {
		a.Name = strings.TrimSpace(*p.Name)
	}
	if p.Description != nil {
		a.Description = *p.Description
	}
	if p.ClearProject {
		a.ProjectID = nil
	} else if p.ProjectID != nil {
		v := *p.ProjectID
		a.ProjectID = &v
	}
	if p.ClearWebhookSlug {
		a.WebhookSlug = nil
	} else if p.WebhookSlug != nil {
		v := *p.WebhookSlug
		a.WebhookSlug = &v
	}
}

func applyAutomationExecPatch(a *Automation, p AutomationPatch) {
	if p.WorkspacePath != nil {
		a.WorkspacePath = *p.WorkspacePath
	}
	if p.TriggerType != nil {
		a.TriggerType = *p.TriggerType
	}
	if p.TriggerConfigJSON != nil {
		a.TriggerConfigJSON = *p.TriggerConfigJSON
	}
	if p.Prompt != nil {
		a.Prompt = *p.Prompt
	}
	if p.GraphSpecJSON != nil {
		a.GraphSpecJSON = canonicalizeGraphSpecJSON(*p.GraphSpecJSON)
	}
	if p.SessionMode != nil {
		a.SessionMode = *p.SessionMode
	}
	applyAutomationExecFlagsPatch(a, p)
}

func applyAutomationExecFlagsPatch(a *Automation, p AutomationPatch) {
	if p.ClearReuseSession {
		a.ReuseSessionID = nil
	} else if p.ReuseSessionID != nil {
		v := *p.ReuseSessionID
		a.ReuseSessionID = &v
	}
	if p.PolicyMode != nil && (*p.PolicyMode == config.ModeReadOnly || *p.PolicyMode == config.ModeSandboxAuto) {
		a.PolicyMode = *p.PolicyMode
	}
	if p.PreflightScript != nil {
		a.PreflightScript = *p.PreflightScript
	}
	if p.NoAgent != nil {
		a.NoAgent = *p.NoAgent
	}
	if p.CheckpointGit != nil {
		a.CheckpointGit = *p.CheckpointGit
	}
	if p.AllowUnscreenedWebhook != nil {
		a.AllowUnscreenedWebhook = *p.AllowUnscreenedWebhook
	}
	if p.SecretBindingsJSON != nil {
		a.SecretBindingsJSON = canonicalizeBindingsJSON(*p.SecretBindingsJSON)
	}
}

func applyAutomationRuntimePatch(a *Automation, p AutomationPatch) {
	if p.ClearModelID {
		a.ModelID = nil
	} else if p.ModelID != nil {
		v := *p.ModelID
		a.ModelID = &v
	}
	if p.ClearReasoningEffort {
		a.ReasoningEffort = nil
	} else if p.ReasoningEffort != nil {
		v := *p.ReasoningEffort
		a.ReasoningEffort = &v
	}
	if p.IdleTimeoutSec != nil {
		a.IdleTimeoutSec = *p.IdleTimeoutSec
	}
	if p.RetentionRuns != nil {
		a.RetentionRuns = *p.RetentionRuns
	}
	if p.MaxRunsPerHour != nil {
		a.MaxRunsPerHour = *p.MaxRunsPerHour
	}
	if p.NotifyPolicy != nil {
		a.NotifyPolicy = *p.NotifyPolicy
	}
	if p.AllowOnBattery != nil {
		a.AllowOnBattery = *p.AllowOnBattery
	}
	applyAutomationBudgetPatch(a, p)
}

func applyAutomationBudgetPatch(a *Automation, p AutomationPatch) {
	if p.MaxSteps != nil {
		a.MaxSteps = *p.MaxSteps
	}
	if p.MaxTokensIn != nil {
		a.MaxTokensIn = *p.MaxTokensIn
	}
	if p.MaxTokensOut != nil {
		a.MaxTokensOut = *p.MaxTokensOut
	}
	if p.MaxAttempts != nil {
		a.MaxAttempts = *p.MaxAttempts
	}
}

func updateAutomationRowTx(ctx context.Context, tx *sql.Tx, a Automation) error {
	if _, err := tx.ExecContext(ctx, `
UPDATE automations
SET name = ?, description = ?, enabled = ?, project_id = ?, workspace_path = ?,
    trigger_type = ?, trigger_config_json = ?, prompt = ?, session_mode = ?, reuse_session_id = ?,
    policy_mode = ?, execution_scope = 'sandbox', model_id = ?, reasoning_effort = ?,
    preflight_script = ?, no_agent = ?, checkpoint_git = ?, allow_unscreened_webhook = ?,
    secret_bindings_json = ?,
    idle_timeout_sec = ?, retention_runs = ?, max_runs_per_hour = ?, notify_policy = ?,
    allow_on_battery = ?, webhook_slug = ?, spec_sha256 = ?, auto_paused_reason = ?,
    revision = ?, updated_at = ?, max_steps = ?, max_tokens_in = ?, max_tokens_out = ?,
    max_attempts = ?, graph_spec_json = ?
WHERE id = ? AND deleted_at IS NULL`,
		a.Name, a.Description, boolToInt(a.Enabled), a.ProjectID, a.WorkspacePath,
		string(a.TriggerType), a.TriggerConfigJSON, a.Prompt, a.SessionMode, a.ReuseSessionID,
		string(a.PolicyMode), a.ModelID, a.ReasoningEffort, a.PreflightScript,
		boolToInt(a.NoAgent), boolToInt(a.CheckpointGit), boolToInt(a.AllowUnscreenedWebhook),
		a.SecretBindingsJSON, a.IdleTimeoutSec, a.RetentionRuns, a.MaxRunsPerHour, a.NotifyPolicy,
		boolToInt(a.AllowOnBattery), a.WebhookSlug, a.SpecSHA256, a.AutoPausedReason,
		a.Revision, a.UpdatedAt.UnixMilli(), a.MaxSteps, a.MaxTokensIn, a.MaxTokensOut, a.MaxAttempts, a.GraphSpecJSON, a.ID,
	); err != nil {
		if isSQLiteUniqueConstraint(err) {
			return fmt.Errorf("%w: automation name or webhook slug already exists", ErrConflict)
		}
		return fmt.Errorf("store: update automation %s: %w", a.ID, err)
	}
	return nil
}

// EnableAutomation activates an automation only if expectedSpecSHA256 matches the persisted hash.
func (s *Store) EnableAutomation(ctx context.Context, id, expectedSpecSHA256 string, nextRunAtMS *int64) (Automation, error) {
	var out Automation
	nowMS := s.nowMS()
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		curr, err := scanAutomation(tx.QueryRowContext(ctx, automationSelectSQL+" WHERE id = ? AND deleted_at IS NULL", id))
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("store: load automation for enable: %w", err)
		}
		if expectedSpecSHA256 != "" && curr.SpecSHA256 != expectedSpecSHA256 {
			return ErrAutomationSpecChanged
		}
		if expectedSpecSHA256 == "" {
			return fmt.Errorf("%w: expected_spec_sha256 required", ErrAutomationSpecChanged)
		}
		if _, err := tx.ExecContext(ctx, `
UPDATE automations
SET enabled = 1, consecutive_failures = 0, auto_paused_reason = NULL, updated_at = ?
WHERE id = ? AND deleted_at IS NULL`, nowMS, id); err != nil {
			return fmt.Errorf("store: enable automation %s: %w", id, err)
		}
		if nextRunAtMS != nil {
			if _, err := tx.ExecContext(ctx, `
UPDATE scheduler_jobs
SET state = 'active', next_run_at_ms = ?, schedule_generation = schedule_generation + 1
WHERE automation_id = ?`, *nextRunAtMS, id); err != nil {
				return fmt.Errorf("store: activate scheduler_job %s: %w", id, err)
			}
		}
		curr.Enabled = true
		curr.ConsecutiveFailures = 0
		curr.AutoPausedReason = nil
		curr.UpdatedAt = timeFromMS(nowMS)
		out = curr
		return nil
	})
	if err != nil {
		return Automation{}, err
	}
	return out, nil
}

// DisableAutomation pauses an automation and its scheduler job.
func (s *Store) DisableAutomation(ctx context.Context, id string) (Automation, error) {
	return s.setAutomationDisabled(ctx, id, nil)
}

// AutoPauseAutomation disables an automation with an explicit circuit-breaker reason.
func (s *Store) AutoPauseAutomation(ctx context.Context, id, reason string) (Automation, error) {
	return s.setAutomationDisabled(ctx, id, &reason)
}

func (s *Store) setAutomationDisabled(ctx context.Context, id string, reason *string) (Automation, error) {
	var out Automation
	nowMS := s.nowMS()
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		curr, err := scanAutomation(tx.QueryRowContext(ctx, automationSelectSQL+" WHERE id = ? AND deleted_at IS NULL", id))
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("store: load automation for disable: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
UPDATE automations SET enabled = 0, auto_paused_reason = ?, updated_at = ?
WHERE id = ? AND deleted_at IS NULL`, reason, nowMS, id); err != nil {
			return fmt.Errorf("store: disable automation %s: %w", id, err)
		}
		if err := pauseSchedulerJobTx(ctx, tx, id); err != nil {
			return err
		}
		curr.Enabled = false
		curr.AutoPausedReason = reason
		curr.UpdatedAt = timeFromMS(nowMS)
		out = curr
		return nil
	})
	if err != nil {
		return Automation{}, err
	}
	return out, nil
}

// DeleteAutomation soft-deletes an automation, disables triggers, and cancels queued runs.
func (s *Store) DeleteAutomation(ctx context.Context, id string) error {
	nowMS := s.nowMS()
	return s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
UPDATE automations SET enabled = 0, deleted_at = ?, updated_at = ?
WHERE id = ? AND deleted_at IS NULL`, nowMS, nowMS, id)
		if err != nil {
			return fmt.Errorf("store: delete automation %s: %w", id, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		if err := pauseSchedulerJobTx(ctx, tx, id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
UPDATE automation_runs
SET status = 'cancelled', error_code = 'AUTOMATION_DELETED', finished_at = ?
WHERE automation_id = ? AND status = 'queued'`, nowMS, id)
		return err
	})
}

// IncrementWebhookSecretGen rotates the derived webhook signing secret generation.
func (s *Store) IncrementWebhookSecretGen(ctx context.Context, id string) (int, error) {
	var gen int
	nowMS := s.nowMS()
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `
UPDATE automations SET webhook_secret_gen = webhook_secret_gen + 1, updated_at = ?
WHERE id = ? AND deleted_at IS NULL
RETURNING webhook_secret_gen`, nowMS, id).Scan(&gen)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("store: rotate webhook secret %s: %w", id, err)
		}
		return nil
	})
	return gen, err
}

// HasActiveAutomationsForWorkspace reports whether any non-deleted automation targets workspacePath.
func (s *Store) HasActiveAutomationsForWorkspace(ctx context.Context, workspacePath string) (bool, error) {
	var count int
	if err := s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM automations WHERE workspace_path = ? AND deleted_at IS NULL",
		workspacePath,
	).Scan(&count); err != nil {
		return false, fmt.Errorf("store: check workspace automations: %w", err)
	}
	return count > 0, nil
}

// IsAutomationReuseSession reports whether any non-deleted automation pins sessionID for reuse.
func (s *Store) IsAutomationReuseSession(ctx context.Context, sessionID string) (bool, error) {
	var count int
	if err := s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM automations WHERE reuse_session_id = ? AND deleted_at IS NULL",
		sessionID,
	).Scan(&count); err != nil {
		return false, fmt.Errorf("store: check reuse session: %w", err)
	}
	return count > 0, nil
}

const automationSelectSQL = `
SELECT id, name, description, enabled, project_id, workspace_path, trigger_type, trigger_config_json,
       prompt, session_mode, reuse_session_id, policy_mode, execution_scope, model_id, reasoning_effort,
       preflight_script, no_agent, checkpoint_git, allow_unscreened_webhook, secret_bindings_json,
       idle_timeout_sec, retention_runs, max_runs_per_hour, notify_policy, allow_on_battery, webhook_slug,
       webhook_secret_gen, spec_sha256, consecutive_failures, auto_paused_reason, revision,
       created_at, updated_at, deleted_at, max_steps, max_tokens_in, max_tokens_out, max_attempts, graph_spec_json
FROM automations`

func scanAutomation(r rowScanner) (Automation, error) {
	var (
		a                                                     Automation
		enabled, noAgent, ckpt, allowUnscreened, allowBattery int
		projectID, reuseID, modelID, effort, slug, paused     sql.NullString
		triggerType, policyMode                               string
		createdMS, updatedMS                                  int64
		deletedMS                                             sql.NullInt64
	)
	if err := r.Scan(
		&a.ID, &a.Name, &a.Description, &enabled, &projectID, &a.WorkspacePath,
		&triggerType, &a.TriggerConfigJSON, &a.Prompt, &a.SessionMode, &reuseID,
		&policyMode, &a.ExecutionScope, &modelID, &effort, &a.PreflightScript,
		&noAgent, &ckpt, &allowUnscreened, &a.SecretBindingsJSON, &a.IdleTimeoutSec, &a.RetentionRuns,
		&a.MaxRunsPerHour, &a.NotifyPolicy, &allowBattery, &slug, &a.WebhookSecretGen,
		&a.SpecSHA256, &a.ConsecutiveFailures, &paused, &a.Revision,
		&createdMS, &updatedMS, &deletedMS, &a.MaxSteps, &a.MaxTokensIn, &a.MaxTokensOut, &a.MaxAttempts, &a.GraphSpecJSON,
	); err != nil {
		return Automation{}, err
	}
	a.Enabled = enabled != 0
	a.NoAgent = noAgent != 0
	a.CheckpointGit = ckpt != 0
	a.AllowUnscreenedWebhook = allowUnscreened != 0
	a.AllowOnBattery = allowBattery != 0
	a.ProjectID = nullStringPtr(projectID)
	a.ReuseSessionID = nullStringPtr(reuseID)
	a.ModelID = nullStringPtr(modelID)
	a.ReasoningEffort = nullStringPtr(effort)
	a.WebhookSlug = nullStringPtr(slug)
	a.AutoPausedReason = nullStringPtr(paused)
	a.TriggerType = AutomationTriggerType(triggerType)
	a.PolicyMode = config.ApprovalMode(policyMode)
	a.CreatedAt = timeFromMS(createdMS)
	a.UpdatedAt = timeFromMS(updatedMS)
	if deletedMS.Valid {
		t := timeFromMS(deletedMS.Int64)
		a.DeletedAt = &t
	}
	return a, nil
}
