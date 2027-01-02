package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const agentRunSelectSQL = `
SELECT id, parent_session_id, child_session_id, parent_run_id, group_id, node_key,
       role, goal, depth, status, workspace_mode, worktree_path,
       spec_json, failure_class, attempt, max_attempts, attempts_json,
       output_summary, output_blob_id, error_text,
       steps_used, tokens_input, tokens_output,
       created_at, started_at, finished_at
FROM agent_runs`

// CreateAgentRun inserts a new delegated subagent run record.
func (s *Store) CreateAgentRun(ctx context.Context, run AgentRun) (AgentRun, error) {
	normalizeAgentRunDefaults(&run, s.nowFn().UTC())

	_, err := s.db.ExecContext(ctx, `
INSERT INTO agent_runs (
  id, parent_session_id, child_session_id, parent_run_id, group_id, node_key,
  role, goal, depth, status, workspace_mode, worktree_path,
  spec_json, failure_class, attempt, max_attempts, attempts_json,
  output_summary, output_blob_id, error_text,
  steps_used, tokens_input, tokens_output,
  created_at, started_at, finished_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		run.ID, run.ParentSessionID, nullableString(run.ChildSessionID), run.ParentRunID, run.GroupID, run.NodeKey,
		string(run.Role), run.Goal, run.Depth, string(run.Status), run.WorkspaceMode, run.WorktreePath,
		run.SpecJSON, string(run.FailureClass), run.Attempt, run.MaxAttempts, run.AttemptsJSON,
		run.OutputSummary, run.OutputBlobID, run.ErrorText,
		max(run.StepsUsed, 0), max(run.TokensInput, 0), max(run.TokensOutput, 0),
		run.CreatedAt.UTC().UnixMilli(), nullableTimeMS(run.StartedAt), nullableTimeMS(run.FinishedAt),
	)
	if err != nil {
		return AgentRun{}, fmt.Errorf("store: insert agent_run %s: %w", run.ID, err)
	}
	return run, nil
}

func normalizeAgentRunDefaults(run *AgentRun, now time.Time) {
	if run.ID == "" {
		run.ID = NewID()
	}
	if !run.Role.Valid() {
		run.Role = AgentRoleResearch
	}
	if run.Status == "" {
		run.Status = AgentRunQueued
	}
	if run.Depth <= 0 {
		run.Depth = 1
	}
	if run.WorkspaceMode == "" {
		run.WorkspaceMode = "inherit"
	}
	if run.SpecJSON == "" {
		run.SpecJSON = "{}"
	}
	if run.AttemptsJSON == "" {
		run.AttemptsJSON = "[]"
	}
	if run.Attempt <= 0 {
		run.Attempt = 1
	}
	if run.MaxAttempts <= 0 {
		run.MaxAttempts = 1
	}
	if run.MaxAttempts > MaxGraphAttempts {
		run.MaxAttempts = MaxGraphAttempts
	}
	if run.Status != AgentRunFailed {
		run.FailureClass = FailureClassNone
	}
	if run.CreatedAt.IsZero() {
		run.CreatedAt = now
	}
}

// UpdateAgentRun updates mutable lifecycle fields, summaries, and token metrics for an agent run.
func (s *Store) UpdateAgentRun(ctx context.Context, run AgentRun) error {
	if run.SpecJSON == "" {
		run.SpecJSON = "{}"
	}
	if run.AttemptsJSON == "" {
		run.AttemptsJSON = "[]"
	}
	if run.Attempt <= 0 {
		run.Attempt = 1
	}
	if run.MaxAttempts <= 0 {
		run.MaxAttempts = 1
	}
	if run.MaxAttempts > MaxGraphAttempts {
		run.MaxAttempts = MaxGraphAttempts
	}
	if run.Status != AgentRunFailed {
		run.FailureClass = FailureClassNone
	}
	res, err := s.db.ExecContext(ctx, `
UPDATE agent_runs
SET child_session_id = ?,
    status = ?,
    worktree_path = ?,
    spec_json = ?,
    failure_class = ?,
    attempt = ?,
    max_attempts = ?,
    attempts_json = ?,
    output_summary = ?,
    output_blob_id = ?,
    error_text = ?,
    steps_used = ?,
    tokens_input = ?,
    tokens_output = ?,
    started_at = ?,
    finished_at = ?
WHERE id = ?`,
		nullableString(run.ChildSessionID),
		string(run.Status), run.WorktreePath,
		run.SpecJSON, string(run.FailureClass), run.Attempt, run.MaxAttempts, run.AttemptsJSON,
		run.OutputSummary, run.OutputBlobID, run.ErrorText,
		max(run.StepsUsed, 0), max(run.TokensInput, 0), max(run.TokensOutput, 0),
		nullableTimeMS(run.StartedAt), nullableTimeMS(run.FinishedAt), run.ID,
	)
	if err != nil {
		return fmt.Errorf("store: update agent_run %s: %w", run.ID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetAgentRun loads a single agent_runs row by ID.
func (s *Store) GetAgentRun(ctx context.Context, id string) (AgentRun, error) {
	run, err := scanAgentRun(s.db.QueryRowContext(ctx, agentRunSelectSQL+" WHERE id = ?", id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AgentRun{}, ErrNotFound
		}
		return AgentRun{}, fmt.Errorf("store: get agent_run %s: %w", id, err)
	}
	return run, nil
}

// ListAgentRuns returns all subagent runs belonging to parentSessionID ordered chronologically.
func (s *Store) ListAgentRuns(ctx context.Context, parentSessionID string) ([]AgentRun, error) {
	rows, err := s.db.QueryContext(ctx,
		agentRunSelectSQL+" WHERE parent_session_id = ? ORDER BY created_at ASC, id ASC",
		parentSessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list agent_runs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]AgentRun, 0)
	for rows.Next() {
		run, scanErr := scanAgentRun(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("store: scan agent_run: %w", scanErr)
		}
		out = append(out, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate agent_runs: %w", err)
	}
	return out, nil
}

// ListAgentRunsByGroup returns all subagent runs belonging to (parentSessionID, groupID) ordered chronologically.
func (s *Store) ListAgentRunsByGroup(ctx context.Context, parentSessionID, groupID string) ([]AgentRun, error) {
	rows, err := s.db.QueryContext(ctx,
		agentRunSelectSQL+" WHERE parent_session_id = ? AND group_id = ? ORDER BY created_at ASC, id ASC",
		parentSessionID, groupID,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list agent_runs by group: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]AgentRun, 0)
	for rows.Next() {
		run, scanErr := scanAgentRun(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("store: scan agent_run: %w", scanErr)
		}
		out = append(out, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate agent_runs by group: %w", err)
	}
	return out, nil
}

// CreateAgentEdge records a directed DAG edge (from_run_id -> to_run_id).
func (s *Store) CreateAgentEdge(ctx context.Context, edge AgentEdge) (AgentEdge, error) {
	if edge.ID == "" {
		edge.ID = NewID()
	}
	if edge.EdgeKind == "" {
		edge.EdgeKind = "depends_on"
	}
	if edge.CreatedAt.IsZero() {
		edge.CreatedAt = s.nowFn().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO agent_edges (id, parent_session_id, from_run_id, to_run_id, edge_kind, created_at)
VALUES (?, ?, ?, ?, ?, ?)`,
		edge.ID, edge.ParentSessionID, edge.FromRunID, edge.ToRunID, edge.EdgeKind, edge.CreatedAt.UTC().UnixMilli(),
	)
	if err != nil {
		return AgentEdge{}, fmt.Errorf("store: insert agent_edge %s->%s: %w", edge.FromRunID, edge.ToRunID, err)
	}
	return edge, nil
}

// ListAgentEdges returns all DAG edges belonging to parentSessionID ordered chronologically.
func (s *Store) ListAgentEdges(ctx context.Context, parentSessionID string) ([]AgentEdge, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, parent_session_id, from_run_id, to_run_id, edge_kind, created_at
FROM agent_edges
WHERE parent_session_id = ?
ORDER BY created_at ASC, id ASC`, parentSessionID)
	if err != nil {
		return nil, fmt.Errorf("store: list agent_edges: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]AgentEdge, 0)
	for rows.Next() {
		var e AgentEdge
		var createdMS int64
		if scanErr := rows.Scan(&e.ID, &e.ParentSessionID, &e.FromRunID, &e.ToRunID, &e.EdgeKind, &createdMS); scanErr != nil {
			return nil, fmt.Errorf("store: scan agent_edge: %w", scanErr)
		}
		e.CreatedAt = timeFromMS(createdMS)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate agent_edges: %w", err)
	}
	return out, nil
}

// ListPendingApprovalsForSubtree returns pending approvals for sessionID or any child session under it.
func (s *Store) ListPendingApprovalsForSubtree(ctx context.Context, sessionID string) ([]ApprovalView, error) {
	rows, err := s.db.QueryContext(ctx,
		approvalViewSelectSQL+`
INNER JOIN sessions s ON s.id = a.session_id
WHERE a.decision = 'pending' AND (a.session_id = ? OR s.parent_session_id = ?)
ORDER BY a.created_at ASC`,
		sessionID, sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list subtree pending approvals: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]ApprovalView, 0)
	for rows.Next() {
		view, scanErr := scanApprovalView(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("store: scan subtree approval view: %w", scanErr)
		}
		out = append(out, view)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate subtree approvals: %w", err)
	}
	return out, nil
}

func scanAgentRun(r rowScanner) (AgentRun, error) {
	var (
		run          AgentRun
		childSession sql.NullString
		parentRun    sql.NullString
		role         string
		status       string
		failureClass string
		outSummary   sql.NullString
		outBlobID    sql.NullString
		errText      sql.NullString
		createdMS    int64
		startedMS    sql.NullInt64
		finishedMS   sql.NullInt64
	)
	err := r.Scan(
		&run.ID, &run.ParentSessionID, &childSession, &parentRun, &run.GroupID, &run.NodeKey,
		&role, &run.Goal, &run.Depth, &status, &run.WorkspaceMode, &run.WorktreePath,
		&run.SpecJSON, &failureClass, &run.Attempt, &run.MaxAttempts, &run.AttemptsJSON,
		&outSummary, &outBlobID, &errText,
		&run.StepsUsed, &run.TokensInput, &run.TokensOutput,
		&createdMS, &startedMS, &finishedMS,
	)
	if err != nil {
		return AgentRun{}, err
	}
	if childSession.Valid {
		run.ChildSessionID = childSession.String
	}
	run.ParentRunID = nullStringPtr(parentRun)
	run.Role = AgentRole(role)
	run.Status = AgentRunStatus(status)
	run.FailureClass = AgentFailureClass(failureClass)
	run.OutputSummary = nullStringPtr(outSummary)
	run.OutputBlobID = nullStringPtr(outBlobID)
	run.ErrorText = nullStringPtr(errText)
	run.CreatedAt = timeFromMS(createdMS)
	run.StartedAt = nullTimeFromMS(startedMS)
	run.FinishedAt = nullTimeFromMS(finishedMS)
	return run, nil
}

func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}
