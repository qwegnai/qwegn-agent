package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

const approvalViewSelectSQL = `
SELECT a.id, a.session_id, a.tool_run_id, a.decision, a.risk_summary,
       a.created_at, a.decided_at, a.expires_at,
       t.tool_name, t.args_json, t.guard_verdict, t.guard_confidence,
       t.guard_reason, t.guard_red_line, t.guard_degraded
FROM approvals a
INNER JOIN tool_runs t ON t.id = a.tool_run_id`

// CreateApproval inserts a pending approval gate bound to a tool_run.
func (s *Store) CreateApproval(ctx context.Context, ap Approval) (Approval, error) {
	if ap.ID == "" {
		ap.ID = NewID()
	}
	if ap.Decision == "" {
		ap.Decision = ApprovalPending
	}
	if ap.CreatedAt.IsZero() {
		ap.CreatedAt = s.nowFn().UTC()
	}

	_, err := s.db.ExecContext(ctx, `
INSERT INTO approvals (id, session_id, tool_run_id, decision, risk_summary, created_at, decided_at, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		ap.ID, ap.SessionID, ap.ToolRunID, string(ap.Decision), ap.RiskSummary,
		ap.CreatedAt.UnixMilli(), nullableTimeMS(ap.DecidedAt), ap.ExpiresAt.UnixMilli(),
	)
	if err != nil {
		return Approval{}, fmt.Errorf("store: insert approval %s: %w", ap.ID, err)
	}
	return ap, nil
}

// GetApprovalView returns an approval joined with tool_runs metadata or ErrNotFound.
func (s *Store) GetApprovalView(ctx context.Context, id string) (ApprovalView, error) {
	view, err := scanApprovalView(s.db.QueryRowContext(ctx, approvalViewSelectSQL+" WHERE a.id = ?", id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ApprovalView{}, ErrNotFound
		}
		return ApprovalView{}, fmt.Errorf("store: get approval %s: %w", id, err)
	}
	return view, nil
}

// ResolveApproval atomically transitions a pending approval inside BEGIN IMMEDIATE.
// For human decisions (approved_once, approved_session, denied), requires expires_at >= resolvedAt.
// For ApprovalExpired, transitions only when pending (timer expiry).
func (s *Store) ResolveApproval(
	ctx context.Context,
	id string,
	decision ApprovalStatus,
	resolvedAt time.Time,
) (ApprovalView, error) {
	if resolvedAt.IsZero() {
		resolvedAt = s.nowFn().UTC()
	}
	nowMS := resolvedAt.UTC().UnixMilli()

	var (
		resolved    ApprovalView
		conflictErr error
	)
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		var res sql.Result
		var err error
		if decision == ApprovalExpired {
			res, err = tx.ExecContext(ctx, `
UPDATE approvals
SET decision = 'expired', decided_at = ?
WHERE id = ? AND decision = 'pending' AND expires_at <= ?`, nowMS, id, nowMS)
		} else {
			res, err = tx.ExecContext(ctx, `
UPDATE approvals
SET decision = ?, decided_at = ?
WHERE id = ? AND decision = 'pending' AND expires_at >= ?`, string(decision), nowMS, id, nowMS)
		}
		if err != nil {
			return fmt.Errorf("store: resolve approval %s: %w", id, err)
		}

		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("store: resolve approval rows: %w", err)
		}
		if n == 0 {
			conflictErr = classifyApprovalConflictTx(ctx, tx, id, nowMS)
			// Return nil so any pending -> expired transition committed by classifyApprovalConflictTx persists.
			return nil
		}

		view, err := scanApprovalView(tx.QueryRowContext(ctx, approvalViewSelectSQL+" WHERE a.id = ?", id))
		if err != nil {
			return fmt.Errorf("store: load resolved approval %s: %w", id, err)
		}
		resolved = view
		return nil
	})
	if err != nil {
		return ApprovalView{}, err
	}
	if conflictErr != nil {
		return ApprovalView{}, conflictErr
	}
	return resolved, nil
}

func classifyApprovalConflictTx(ctx context.Context, tx *sql.Tx, id string, nowMS int64) error {
	var currentDecision string
	var expiresMS int64
	err := tx.QueryRowContext(ctx,
		"SELECT decision, expires_at FROM approvals WHERE id = ?", id,
	).Scan(&currentDecision, &expiresMS)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("store: inspect approval conflict %s: %w", id, err)
	}
	if currentDecision == string(ApprovalExpired) {
		return ErrApprovalExpired
	}
	if currentDecision == string(ApprovalPending) && nowMS >= expiresMS {
		_, _ = tx.ExecContext(ctx, `
UPDATE approvals SET decision = 'expired', decided_at = ? WHERE id = ? AND decision = 'pending'`, nowMS, id)
		return ErrApprovalExpired
	}
	return ErrApprovalAlreadyResolved
}

// CancelPendingApproval marks a pending approval expired on explicit user Stop or daemon shutdown.
func (s *Store) CancelPendingApproval(ctx context.Context, id string, cancelledAt time.Time) error {
	if cancelledAt.IsZero() {
		cancelledAt = s.nowFn().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE approvals
SET decision = 'expired', decided_at = ?
WHERE id = ? AND decision = 'pending'`, cancelledAt.UTC().UnixMilli(), id)
	if err != nil {
		return fmt.Errorf("store: cancel pending approval %s: %w", id, err)
	}
	return nil
}

// ListPendingApprovals returns pending approval views for sessionID ordered by creation time.
func (s *Store) ListPendingApprovals(ctx context.Context, sessionID string) ([]ApprovalView, error) {
	rows, err := s.db.QueryContext(ctx,
		approvalViewSelectSQL+" WHERE a.session_id = ? AND a.decision = 'pending' ORDER BY a.created_at ASC",
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list pending approvals: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]ApprovalView, 0)
	for rows.Next() {
		view, err := scanApprovalView(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan approval view: %w", err)
		}
		out = append(out, view)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate approvals: %w", err)
	}
	return out, nil
}

// ListSessionApprovals returns all approval views for sessionID ordered by creation time.
func (s *Store) ListSessionApprovals(ctx context.Context, sessionID string) ([]ApprovalView, error) {
	rows, err := s.db.QueryContext(ctx,
		approvalViewSelectSQL+" WHERE a.session_id = ? ORDER BY a.created_at ASC",
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list session approvals: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]ApprovalView, 0)
	for rows.Next() {
		view, err := scanApprovalView(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan approval view: %w", err)
		}
		out = append(out, view)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate session approvals: %w", err)
	}
	return out, nil
}

// AddSessionAllowRule inserts a session-scoped allow rule. On duplicate
// (session_id, tool_name, pattern), an exact rule is upgraded to subcommand
// while an existing subcommand rule is never downgraded back to exact.
func (s *Store) AddSessionAllowRule(ctx context.Context, rule SessionAllowRule) error {
	if rule.ID == "" {
		rule.ID = NewID()
	}
	if rule.CreatedAt.IsZero() {
		rule.CreatedAt = s.nowFn().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO session_allow_rules (id, session_id, tool_name, pattern, scope_level, created_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(session_id, tool_name, pattern) DO UPDATE SET
  scope_level = CASE
    WHEN excluded.scope_level = 'subcommand' THEN 'subcommand'
    ELSE session_allow_rules.scope_level
  END`,
		rule.ID, rule.SessionID, rule.ToolName, rule.Pattern,
		normalizeScopeLevel(rule.ScopeLevel), rule.CreatedAt.UnixMilli(),
	)
	if err != nil {
		return fmt.Errorf("store: insert session_allow_rule: %w", err)
	}
	return nil
}

// ListSessionAllowRules lists all session-scoped allow rules for sessionID.
func (s *Store) ListSessionAllowRules(ctx context.Context, sessionID string) ([]SessionAllowRule, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, session_id, tool_name, pattern, scope_level, created_at
FROM session_allow_rules
WHERE session_id = ?
ORDER BY created_at ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("store: list session_allow_rules: %w", err)
	}
	defer func() { _ = rows.Close() }()

	rules := make([]SessionAllowRule, 0)
	for rows.Next() {
		var r SessionAllowRule
		var createdMS int64
		if err := rows.Scan(&r.ID, &r.SessionID, &r.ToolName, &r.Pattern, &r.ScopeLevel, &createdMS); err != nil {
			return nil, fmt.Errorf("store: scan session_allow_rule: %w", err)
		}
		r.CreatedAt = timeFromMS(createdMS)
		rules = append(rules, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate session_allow_rules: %w", err)
	}
	return rules, nil
}

// DeleteSessionAllowRule revokes one session-scoped allow rule belonging to sessionID.
func (s *Store) DeleteSessionAllowRule(ctx context.Context, sessionID, ruleID string) error {
	res, err := s.db.ExecContext(ctx, `
DELETE FROM session_allow_rules
WHERE id = ? AND session_id = ?`, ruleID, sessionID)
	if err != nil {
		return fmt.Errorf("store: delete session_allow_rule %s: %w", ruleID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: delete session_allow_rule rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// NormalizeWorkspaceRulePath canonicalizes a workspace path for durable
// workspace_allow_rules scoping (Clean + best-effort EvalSymlinks).
func NormalizeWorkspaceRulePath(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return ""
	}
	cleaned := filepath.Clean(trimmed)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	return cleaned
}

// AddWorkspaceAllowRule inserts a workspace-scoped allow rule. On duplicate
// (workspace_path, tool_name, pattern), an exact rule is upgraded to subcommand
// while an existing subcommand rule is never downgraded back to exact.
func (s *Store) AddWorkspaceAllowRule(ctx context.Context, rule WorkspaceAllowRule) error {
	wsPath := NormalizeWorkspaceRulePath(rule.WorkspacePath)
	if wsPath == "" {
		return errors.New("store: workspace_path is required for workspace_allow_rule")
	}
	if rule.ID == "" {
		rule.ID = NewID()
	}
	if rule.CreatedAt.IsZero() {
		rule.CreatedAt = s.nowFn().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO workspace_allow_rules (id, workspace_path, tool_name, pattern, scope_level, created_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(workspace_path, tool_name, pattern) DO UPDATE SET
  scope_level = CASE
    WHEN excluded.scope_level = 'subcommand' THEN 'subcommand'
    ELSE workspace_allow_rules.scope_level
  END`,
		rule.ID, wsPath, rule.ToolName, rule.Pattern,
		normalizeScopeLevel(rule.ScopeLevel), rule.CreatedAt.UnixMilli(),
	)
	if err != nil {
		return fmt.Errorf("store: insert workspace_allow_rule: %w", err)
	}
	return nil
}

// ListWorkspaceAllowRules lists all workspace-scoped allow rules for workspacePath.
func (s *Store) ListWorkspaceAllowRules(ctx context.Context, workspacePath string) ([]WorkspaceAllowRule, error) {
	wsPath := NormalizeWorkspaceRulePath(workspacePath)
	if wsPath == "" {
		return []WorkspaceAllowRule{}, nil
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, workspace_path, tool_name, pattern, scope_level, created_at
FROM workspace_allow_rules
WHERE workspace_path = ?
ORDER BY created_at ASC`, wsPath)
	if err != nil {
		return nil, fmt.Errorf("store: list workspace_allow_rules: %w", err)
	}
	defer func() { _ = rows.Close() }()

	rules := make([]WorkspaceAllowRule, 0)
	for rows.Next() {
		var r WorkspaceAllowRule
		var createdMS int64
		if err := rows.Scan(&r.ID, &r.WorkspacePath, &r.ToolName, &r.Pattern, &r.ScopeLevel, &createdMS); err != nil {
			return nil, fmt.Errorf("store: scan workspace_allow_rule: %w", err)
		}
		r.CreatedAt = timeFromMS(createdMS)
		rules = append(rules, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate workspace_allow_rules: %w", err)
	}
	return rules, nil
}

// DeleteWorkspaceAllowRule revokes one workspace-scoped allow rule belonging to workspacePath.
func (s *Store) DeleteWorkspaceAllowRule(ctx context.Context, workspacePath, ruleID string) error {
	wsPath := NormalizeWorkspaceRulePath(workspacePath)
	if wsPath == "" {
		return ErrNotFound
	}
	res, err := s.db.ExecContext(ctx, `
DELETE FROM workspace_allow_rules
WHERE id = ? AND workspace_path = ?`, ruleID, wsPath)
	if err != nil {
		return fmt.Errorf("store: delete workspace_allow_rule %s: %w", ruleID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: delete workspace_allow_rule rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// normalizeScopeLevel maps empty/unknown scope values to the exact default.
func normalizeScopeLevel(level string) string {
	switch level {
	case "subcommand":
		return "subcommand"
	default:
		return "exact"
	}
}

func scanApprovalView(r rowScanner) (ApprovalView, error) {
	var (
		v         ApprovalView
		decision  string
		createdMS int64
		decidedMS sql.NullInt64
		expiresMS int64
		verdict   string
		conf      sql.NullFloat64
		reason    sql.NullString
		redLine   int
		degraded  int
	)
	err := r.Scan(
		&v.ID, &v.SessionID, &v.ToolRunID, &decision, &v.RiskSummary,
		&createdMS, &decidedMS, &expiresMS,
		&v.ToolName, &v.ArgsJSON, &verdict, &conf, &reason, &redLine, &degraded,
	)
	if err != nil {
		return ApprovalView{}, err
	}
	v.Decision = ApprovalStatus(decision)
	v.CreatedAt = timeFromMS(createdMS)
	v.DecidedAt = nullTimeFromMS(decidedMS)
	v.ExpiresAt = timeFromMS(expiresMS)
	v.GuardVerdict = GuardVerdict(verdict)
	v.GuardConfidence = nullFloatPtr(conf)
	v.GuardReason = nullStringPtr(reason)
	v.GuardRedLine = redLine != 0
	v.GuardDegraded = degraded != 0
	v.ArgsPreview = buildArgsPreview(v.ToolName, v.ArgsJSON)
	return v, nil
}

func buildArgsPreview(toolName, argsJSON string) string {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(argsJSON), &parsed); err == nil {
		if toolName == "run_shell" {
			if cmd, ok := parsed["command"].(string); ok {
				return truncatePreview(cmd, 240)
			}
		}
		if path, ok := parsed["path"].(string); ok {
			return truncatePreview(path, 240)
		}
		if ws, ok := parsed["workspace_path"].(string); ok {
			return truncatePreview(ws, 240)
		}
	}
	return truncatePreview(strings.TrimSpace(argsJSON), 240)
}

func truncatePreview(s string, maxChars int) string {
	runes := []rune(s)
	if len(runes) <= maxChars {
		return s
	}
	return string(runes[:maxChars]) + "…"
}
