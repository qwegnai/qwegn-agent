package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const defaultVaultAuditLimit = 50

func parseStringSliceJSON(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil
	}
	return out
}

func marshalStringSliceJSON(items []string) string {
	if len(items) == 0 {
		return "[]"
	}
	b, err := json.Marshal(items)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func loadSecretSnapshotsTx(ctx context.Context, tx *sql.Tx, bindingsJSON string) []SecretBindingSnapshot {
	names := parseStringSliceJSON(bindingsJSON)
	if len(names) == 0 {
		return nil
	}
	out := make([]SecretBindingSnapshot, 0, len(names))
	for _, name := range names {
		snap := SecretBindingSnapshot{Name: name}
		var id, mode, hostsJSON, binsJSON string
		err := tx.QueryRowContext(ctx, `
SELECT id, exposure_mode, allowed_hosts_json, allowed_bins_json
FROM vault_secrets WHERE name = ? AND scope != 'session'`, name).Scan(&id, &mode, &hostsJSON, &binsJSON)
		if err == nil {
			snap.SecretID = id
			snap.ExposureMode = mode
			snap.AllowedHosts = parseStringSliceJSON(hostsJSON)
			snap.AllowedBins = parseStringSliceJSON(binsJSON)
		}
		out = append(out, snap)
	}
	return out
}

// CreateVaultSecret inserts a new encrypted secret row into vault_secrets.
func (s *Store) CreateVaultSecret(ctx context.Context, sec VaultSecret) (VaultSecret, error) {
	now := s.nowFn().UTC()
	if sec.ID == "" {
		sec.ID = NewID()
	}
	if sec.KeyVersion <= 0 {
		sec.KeyVersion = 1
	}
	if sec.CreatedAt.IsZero() {
		sec.CreatedAt = now
	}
	if sec.UpdatedAt.IsZero() {
		sec.UpdatedAt = sec.CreatedAt
	}
	var sessID sql.NullString
	if strings.TrimSpace(sec.SessionID) != "" {
		sessID = sql.NullString{String: strings.TrimSpace(sec.SessionID), Valid: true}
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO vault_secrets (
  id, name, description, exposure_mode, scope, workspace_path, session_id,
  allowed_hosts_json, allowed_bins_json, header_name, header_format,
  ciphertext, nonce, key_version, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sec.ID, sec.Name, sec.Description, sec.ExposureMode, sec.Scope, sec.WorkspacePath, sessID,
		marshalStringSliceJSON(sec.AllowedHosts), marshalStringSliceJSON(sec.AllowedBins),
		sec.HeaderName, sec.HeaderFormat, sec.Ciphertext, sec.Nonce, sec.KeyVersion,
		sec.CreatedAt.UnixMilli(), sec.UpdatedAt.UnixMilli(),
	)
	if err != nil {
		if isSQLiteUniqueConstraint(err) {
			return VaultSecret{}, fmt.Errorf("%w: secret %q already exists", ErrConflict, sec.Name)
		}
		return VaultSecret{}, fmt.Errorf("store: insert vault secret %q: %w", sec.Name, err)
	}
	return sec, nil
}

// CountVaultSecrets returns the total number of stored secrets.
func (s *Store) CountVaultSecrets(ctx context.Context) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM vault_secrets`).Scan(&count); err != nil {
		return 0, fmt.Errorf("store: count vault secrets: %w", err)
	}
	return count, nil
}

//nolint:gosec // G101: SQL SELECT column list, not hardcoded credentials.
const vaultSecretSelectSQL = `
SELECT id, name, description, exposure_mode, scope, workspace_path, session_id,
       allowed_hosts_json, allowed_bins_json, header_name, header_format,
       ciphertext, nonce, key_version, created_at, updated_at, last_used_at
FROM vault_secrets`

func scanVaultSecret(r rowScanner) (VaultSecret, error) {
	var (
		sec                  VaultSecret
		sessID               sql.NullString
		hostsJSON, binsJSON  string
		createdMS, updatedMS int64
		lastUsedMS           sql.NullInt64
	)
	if err := r.Scan(
		&sec.ID, &sec.Name, &sec.Description, &sec.ExposureMode, &sec.Scope, &sec.WorkspacePath, &sessID,
		&hostsJSON, &binsJSON, &sec.HeaderName, &sec.HeaderFormat,
		&sec.Ciphertext, &sec.Nonce, &sec.KeyVersion, &createdMS, &updatedMS, &lastUsedMS,
	); err != nil {
		return VaultSecret{}, err
	}
	if sessID.Valid {
		sec.SessionID = sessID.String
	}
	sec.AllowedHosts = parseStringSliceJSON(hostsJSON)
	sec.AllowedBins = parseStringSliceJSON(binsJSON)
	sec.CreatedAt = timeFromMS(createdMS)
	sec.UpdatedAt = timeFromMS(updatedMS)
	if lastUsedMS.Valid {
		t := timeFromMS(lastUsedMS.Int64)
		sec.LastUsedAt = &t
	}
	return sec, nil
}

// GetVaultSecret loads one secret (including encrypted ciphertext/nonce) by ID.
func (s *Store) GetVaultSecret(ctx context.Context, id string) (VaultSecret, error) {
	sec, err := scanVaultSecret(s.db.QueryRowContext(ctx, vaultSecretSelectSQL+` WHERE id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return VaultSecret{}, ErrNotFound
		}
		return VaultSecret{}, fmt.Errorf("store: get vault secret %s: %w", id, err)
	}
	return sec, nil
}

// GetVaultSecretByName loads one shared (non-session) secret by canonical name.
func (s *Store) GetVaultSecretByName(ctx context.Context, name string) (VaultSecret, error) {
	sec, err := scanVaultSecret(s.db.QueryRowContext(ctx, vaultSecretSelectSQL+` WHERE name = ? AND scope != 'session'`, name))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return VaultSecret{}, ErrNotFound
		}
		return VaultSecret{}, fmt.Errorf("store: get vault secret %q: %w", name, err)
	}
	return sec, nil
}

// GetVaultSecretForSession resolves a session-scoped secret for sessionID first,
// then falls back to shared (global/workspace) secrets.
func (s *Store) GetVaultSecretForSession(ctx context.Context, sessionID, name string) (VaultSecret, error) {
	if sid := strings.TrimSpace(sessionID); sid != "" {
		sec, err := scanVaultSecret(s.db.QueryRowContext(ctx, vaultSecretSelectSQL+` WHERE scope = 'session' AND session_id = ? AND name = ?`, sid, name))
		if err == nil {
			return sec, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return VaultSecret{}, fmt.Errorf("store: get session vault secret %q: %w", name, err)
		}
	}
	return s.GetVaultSecretByName(ctx, name)
}

// ListVaultSecrets returns metadata-only shared (non-session) rows sorted by name.
func (s *Store) ListVaultSecrets(ctx context.Context) ([]VaultSecret, error) {
	return s.ListVaultSecretsForSession(ctx, "")
}

// ListVaultSecretsForSession returns metadata-only shared rows plus, when sessionID is non-empty,
// secrets scoped strictly to that session.
func (s *Store) ListVaultSecretsForSession(ctx context.Context, sessionID string) ([]VaultSecret, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if sid := strings.TrimSpace(sessionID); sid != "" {
		rows, err = s.db.QueryContext(ctx, vaultSecretSelectSQL+` WHERE scope != 'session' OR (scope = 'session' AND session_id = ?) ORDER BY CASE WHEN scope = 'session' THEN 0 ELSE 1 END, name ASC`, sid)
	} else {
		rows, err = s.db.QueryContext(ctx, vaultSecretSelectSQL+` WHERE scope != 'session' ORDER BY name ASC`)
	}
	if err != nil {
		return nil, fmt.Errorf("store: list vault secrets: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]VaultSecret, 0)
	for rows.Next() {
		sec, err := scanVaultSecret(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan vault secret: %w", err)
		}
		sec.Ciphertext = nil
		sec.Nonce = nil
		out = append(out, sec)
	}
	return out, rows.Err()
}

// UpdateVaultSecret updates ciphertext/metadata atomically and optionally disables referencing automations.
func (s *Store) UpdateVaultSecret(ctx context.Context, sec VaultSecret, disableAutos bool, pauseReason string) (VaultSecret, []string, error) {
	sec.UpdatedAt = s.nowFn().UTC()
	var affected []string
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
UPDATE vault_secrets
SET description = ?, exposure_mode = ?, scope = ?, workspace_path = ?,
    allowed_hosts_json = ?, allowed_bins_json = ?, header_name = ?, header_format = ?,
    ciphertext = ?, nonce = ?, key_version = ?, updated_at = ?
WHERE id = ?`,
			sec.Description, sec.ExposureMode, sec.Scope, sec.WorkspacePath,
			marshalStringSliceJSON(sec.AllowedHosts), marshalStringSliceJSON(sec.AllowedBins),
			sec.HeaderName, sec.HeaderFormat, sec.Ciphertext, sec.Nonce, sec.KeyVersion,
			sec.UpdatedAt.UnixMilli(), sec.ID,
		)
		if err != nil {
			return fmt.Errorf("store: update vault secret %s: %w", sec.ID, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		if disableAutos && sec.Scope != "session" {
			var errAuto error
			affected, errAuto = disableAutomationsForSecretTx(ctx, tx, sec.Name, pauseReason, sec.UpdatedAt.UnixMilli())
			if errAuto != nil {
				return errAuto
			}
		}
		return nil
	})
	if err != nil {
		return VaultSecret{}, nil, err
	}
	return sec, affected, nil
}

// DeleteVaultSecret deletes a secret, disables referencing automations, and revokes stale secret grants atomically.
func (s *Store) DeleteVaultSecret(ctx context.Context, id, pauseReason string) (VaultSecret, []string, error) {
	var (
		deleted  VaultSecret
		affected []string
	)
	nowMS := s.nowMS()
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		sec, err := scanVaultSecret(tx.QueryRowContext(ctx, vaultSecretSelectSQL+` WHERE id = ?`, id))
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("store: load vault secret for delete: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM vault_secrets WHERE id = ?`, id); err != nil {
			return fmt.Errorf("store: delete vault secret %s: %w", id, err)
		}
		if sec.Scope != "session" {
			affected, err = disableAutomationsForSecretTx(ctx, tx, sec.Name, pauseReason, nowMS)
			if err != nil {
				return err
			}
		}
		sec.Ciphertext = nil
		sec.Nonce = nil
		deleted = sec
		return nil
	})
	if err != nil {
		return VaultSecret{}, nil, err
	}
	return deleted, affected, nil
}

// TouchVaultSecretLastUsed updates last_used_at for secID.
func (s *Store) TouchVaultSecretLastUsed(ctx context.Context, secID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE vault_secrets SET last_used_at = ? WHERE id = ?`, s.nowMS(), secID)
	return err
}

func disableAutomationsForSecretTx(ctx context.Context, tx *sql.Tx, secretName, reason string, nowMS int64) ([]string, error) {
	var matched []Automation
	if err := func() error {
		rows, err := tx.QueryContext(ctx, automationSelectSQL+` WHERE deleted_at IS NULL AND secret_bindings_json != '[]'`)
		if err != nil {
			return fmt.Errorf("store: query automations for secret %q: %w", secretName, err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			a, err := scanAutomation(rows)
			if err != nil {
				return fmt.Errorf("store: scan automation for secret %q: %w", secretName, err)
			}
			if slices.Contains(parseStringSliceJSON(a.SecretBindingsJSON), secretName) {
				matched = append(matched, a)
			}
		}
		return rows.Err()
	}(); err != nil {
		return nil, err
	}

	affected := make([]string, 0, len(matched))
	for _, a := range matched {
		a.Enabled = false
		a.AutoPausedReason = &reason
		a.SecretBindingsSnapshot = loadSecretSnapshotsTx(ctx, tx, a.SecretBindingsJSON)
		a.SpecSHA256 = ComputeAutomationSpecHash(a)
		a.Revision++
		a.UpdatedAt = timeFromMS(nowMS)
		if err := updateAutomationRowTx(ctx, tx, a); err != nil {
			return nil, err
		}
		if err := pauseSchedulerJobTx(ctx, tx, a.ID); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM automation_grants WHERE automation_id = ? AND pattern LIKE ?`, a.ID, "secret:"+secretName+":%"); err != nil {
			return nil, fmt.Errorf("store: revoke secret grants for %s: %w", a.ID, err)
		}
		affected = append(affected, a.ID)
	}
	return affected, nil
}

// CreateSecretRequest inserts a pending secret_requests row, rejecting concurrent pending requests in the same session.
func (s *Store) CreateSecretRequest(ctx context.Context, req SecretRequest) (SecretRequest, error) {
	if req.ID == "" {
		req.ID = NewID()
	}
	if req.Status == "" {
		req.Status = SecretRequestPending
	}
	if req.CreatedAt.IsZero() {
		req.CreatedAt = s.nowFn().UTC()
	}
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		var pending int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM secret_requests WHERE session_id = ? AND status = 'pending'`, req.SessionID).Scan(&pending); err != nil {
			return fmt.Errorf("store: check pending secret requests: %w", err)
		}
		if pending > 0 {
			return ErrSecretRequestPending
		}
		_, err := tx.ExecContext(ctx, `
INSERT INTO secret_requests (
  id, session_id, tool_run_id, secret_name, exposure_mode, target_hint, reason, status, created_at, expires_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			req.ID, req.SessionID, req.ToolRunID, req.SecretName, req.ExposureMode,
			req.TargetHint, req.Reason, string(req.Status), req.CreatedAt.UnixMilli(), req.ExpiresAt.UnixMilli(),
		)
		if err != nil {
			return fmt.Errorf("store: insert secret request: %w", err)
		}
		return nil
	})
	if err != nil {
		return SecretRequest{}, err
	}
	return req, nil
}

// GetSecretRequest loads one secret_requests row by ID.
func (s *Store) GetSecretRequest(ctx context.Context, id string) (SecretRequest, error) {
	var (
		req              SecretRequest
		status           string
		createdMS, expMS int64
		resolvedMS       sql.NullInt64
	)
	err := s.db.QueryRowContext(ctx, `
SELECT id, session_id, tool_run_id, secret_name, exposure_mode, target_hint, reason, status, created_at, expires_at, resolved_at
FROM secret_requests WHERE id = ?`, id).Scan(
		&req.ID, &req.SessionID, &req.ToolRunID, &req.SecretName, &req.ExposureMode,
		&req.TargetHint, &req.Reason, &status, &createdMS, &expMS, &resolvedMS,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SecretRequest{}, ErrNotFound
		}
		return SecretRequest{}, fmt.Errorf("store: get secret request %s: %w", id, err)
	}
	req.Status = SecretRequestStatus(status)
	req.CreatedAt = timeFromMS(createdMS)
	req.ExpiresAt = timeFromMS(expMS)
	if resolvedMS.Valid {
		t := timeFromMS(resolvedMS.Int64)
		req.ResolvedAt = &t
	}
	return req, nil
}

// ResolveSecretRequest resolves a pending secret_request belonging to sessionID atomically.
func (s *Store) ResolveSecretRequest(ctx context.Context, sessionID, id string, next SecretRequestStatus) (SecretRequest, error) {
	nowMS := s.nowMS()
	var out SecretRequest
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		var (
			currStatus string
			expMS      int64
		)
		err := tx.QueryRowContext(ctx, `SELECT status, expires_at FROM secret_requests WHERE id = ? AND session_id = ?`, id, sessionID).Scan(&currStatus, &expMS)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("store: load secret request %s: %w", id, err)
		}
		if SecretRequestStatus(currStatus) != SecretRequestPending {
			return ErrSecretRequestAlreadyResolved
		}
		if next != SecretRequestExpired && nowMS > expMS {
			_, _ = tx.ExecContext(ctx, `UPDATE secret_requests SET status = 'expired', resolved_at = ? WHERE id = ?`, nowMS, id)
			return ErrSecretRequestExpired
		}
		if _, err := tx.ExecContext(ctx, `UPDATE secret_requests SET status = ?, resolved_at = ? WHERE id = ?`, string(next), nowMS, id); err != nil {
			return fmt.Errorf("store: resolve secret request %s: %w", id, err)
		}
		return nil
	})
	if err != nil {
		return SecretRequest{}, err
	}
	out, err = s.GetSecretRequest(ctx, id)
	if err != nil {
		return SecretRequest{}, err
	}
	return out, nil
}

// ListPendingSecretRequests returns pending secret requests for sessionID ordered chronologically.
func (s *Store) ListPendingSecretRequests(ctx context.Context, sessionID string) ([]SecretRequest, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, session_id, tool_run_id, secret_name, exposure_mode, target_hint, reason, status, created_at, expires_at, resolved_at
FROM secret_requests WHERE session_id = ? AND status = 'pending' ORDER BY created_at ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("store: list pending secret requests: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]SecretRequest, 0)
	for rows.Next() {
		var (
			req              SecretRequest
			status           string
			createdMS, expMS int64
			resolvedMS       sql.NullInt64
		)
		if err := rows.Scan(
			&req.ID, &req.SessionID, &req.ToolRunID, &req.SecretName, &req.ExposureMode,
			&req.TargetHint, &req.Reason, &status, &createdMS, &expMS, &resolvedMS,
		); err != nil {
			return nil, fmt.Errorf("store: scan secret request: %w", err)
		}
		req.Status = SecretRequestStatus(status)
		req.CreatedAt = timeFromMS(createdMS)
		req.ExpiresAt = timeFromMS(expMS)
		if resolvedMS.Valid {
			t := timeFromMS(resolvedMS.Int64)
			req.ResolvedAt = &t
		}
		out = append(out, req)
	}
	return out, rows.Err()
}

// AppendVaultAudit inserts one sanitized audit record into vault_audit_log.
func (s *Store) AppendVaultAudit(ctx context.Context, e VaultAuditEntry) error {
	if e.ID == "" {
		e.ID = NewID()
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = s.nowFn().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO vault_audit_log (id, secret_id, secret_name, actor_kind, actor_id, action, target, reason, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.ID, e.SecretID, e.SecretName, e.ActorKind, e.ActorID, e.Action, e.Target, e.Reason, e.CreatedAt.UnixMilli(),
	)
	if err != nil {
		return fmt.Errorf("store: insert vault audit entry: %w", err)
	}
	return nil
}

// ListVaultAudit returns the most recent limit (default 50, max 200) audit entries for secretID.
func (s *Store) ListVaultAudit(ctx context.Context, secretID string, limit int) ([]VaultAuditEntry, error) {
	if limit <= 0 {
		limit = defaultVaultAuditLimit
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, secret_id, secret_name, actor_kind, actor_id, action, target, reason, created_at
FROM vault_audit_log WHERE secret_id = ? ORDER BY created_at DESC, id DESC LIMIT ?`, secretID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list vault audit: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]VaultAuditEntry, 0)
	for rows.Next() {
		var (
			e         VaultAuditEntry
			secID     sql.NullString
			createdMS int64
		)
		if err := rows.Scan(&e.ID, &secID, &e.SecretName, &e.ActorKind, &e.ActorID, &e.Action, &e.Target, &e.Reason, &createdMS); err != nil {
			return nil, fmt.Errorf("store: scan vault audit: %w", err)
		}
		e.SecretID = nullStringPtr(secID)
		e.CreatedAt = timeFromMS(createdMS)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListAutomationsReferencingSecret returns IDs and names of non-deleted automations binding secretName.
func (s *Store) ListAutomationsReferencingSecret(ctx context.Context, secretName string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, secret_bindings_json FROM automations WHERE deleted_at IS NULL AND secret_bindings_json != '[]'`)
	if err != nil {
		return nil, fmt.Errorf("store: list automations for secret %q: %w", secretName, err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		if slices.Contains(parseStringSliceJSON(raw), secretName) {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

// Ensure time import is used cleanly in helpers.
var _ = time.UnixMilli
