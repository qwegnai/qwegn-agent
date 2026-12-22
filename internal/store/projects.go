package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

// CreateProject inserts a new project row with sensible defaults.
func (s *Store) CreateProject(ctx context.Context, p Project) (Project, error) {
	now := s.nowFn().UTC()
	if p.ID == "" {
		p.ID = NewID()
	}
	p.WorkspacePath = strings.TrimSpace(p.WorkspacePath)
	p.Name = strings.TrimSpace(p.Name)
	if p.Name == "" {
		if p.WorkspacePath != "" {
			p.Name = filepath.Base(filepath.Clean(p.WorkspacePath))
		}
		if p.Name == "" || p.Name == "." || p.Name == "/" {
			p.Name = "Untitled Project"
		}
	}
	if strings.TrimSpace(p.DefaultPresetID) == "" {
		p.DefaultPresetID = config.DefaultPresetID
	}
	if !p.DefaultApprovalMode.Valid() {
		p.DefaultApprovalMode = config.ModeAsk
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = p.CreatedAt
	}

	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
INSERT INTO projects (
  id, name, workspace_path, default_preset_id, default_system_prompt,
  default_approval_mode, collapsed, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			p.ID, p.Name, p.WorkspacePath, p.DefaultPresetID, p.DefaultSystemPrompt,
			string(p.DefaultApprovalMode), boolToInt(p.Collapsed),
			p.CreatedAt.UnixMilli(), p.UpdatedAt.UnixMilli(),
		)
		if err != nil {
			return fmt.Errorf("store: insert project %s: %w", p.ID, err)
		}
		return nil
	})
	if err != nil {
		return Project{}, err
	}
	return p, nil
}

// GetProject returns one project by ID or ErrNotFound.
func (s *Store) GetProject(ctx context.Context, id string) (Project, error) {
	row := s.db.QueryRowContext(ctx, projectSelectSQL+" WHERE id = ?", id)
	p, err := scanProject(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Project{}, ErrNotFound
		}
		return Project{}, fmt.Errorf("store: get project %s: %w", id, err)
	}
	return p, nil
}

// ListProjects returns all projects ordered by updated_at DESC, along with active session counts.
func (s *Store) ListProjects(ctx context.Context) ([]ProjectSummary, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT p.id, p.name, p.workspace_path, p.default_preset_id, p.default_system_prompt,
       p.default_approval_mode, p.collapsed, p.created_at, p.updated_at,
       COUNT(CASE WHEN s.id IS NOT NULL AND s.status != 'archived' AND s.origin = 'interactive' THEN 1 END) AS session_count
FROM projects p
LEFT JOIN sessions s ON s.project_id = p.id
GROUP BY p.id
ORDER BY p.updated_at DESC, p.id DESC`)
	if err != nil {
		return nil, fmt.Errorf("store: list projects: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]ProjectSummary, 0)
	for rows.Next() {
		var (
			p         Project
			mode      string
			collapsed int
			createdMS int64
			updatedMS int64
			count     int
		)
		if err := rows.Scan(
			&p.ID, &p.Name, &p.WorkspacePath, &p.DefaultPresetID, &p.DefaultSystemPrompt,
			&mode, &collapsed, &createdMS, &updatedMS, &count,
		); err != nil {
			return nil, fmt.Errorf("store: scan project summary: %w", err)
		}
		p.DefaultApprovalMode = config.ApprovalMode(mode)
		p.Collapsed = collapsed != 0
		p.CreatedAt = timeFromMS(createdMS)
		p.UpdatedAt = timeFromMS(updatedMS)
		out = append(out, ProjectSummary{Project: p, SessionCount: count})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate projects: %w", err)
	}
	return out, nil
}

func applyProjectPatch(curr *Project, patch ProjectPatch, now time.Time) bool {
	wsChanged := false
	if patch.Name != nil {
		if trimmed := strings.TrimSpace(*patch.Name); trimmed != "" {
			curr.Name = trimmed
		}
	}
	if patch.WorkspacePath != nil {
		trimmed := strings.TrimSpace(*patch.WorkspacePath)
		if trimmed != curr.WorkspacePath {
			curr.WorkspacePath = trimmed
			wsChanged = true
		}
	}
	if patch.DefaultPresetID != nil {
		if trimmed := strings.TrimSpace(*patch.DefaultPresetID); trimmed != "" {
			curr.DefaultPresetID = trimmed
		}
	}
	if patch.DefaultSystemPrompt != nil {
		curr.DefaultSystemPrompt = *patch.DefaultSystemPrompt
	}
	if patch.DefaultApprovalMode != nil && patch.DefaultApprovalMode.Valid() {
		curr.DefaultApprovalMode = *patch.DefaultApprovalMode
	}
	if patch.Collapsed != nil {
		curr.Collapsed = *patch.Collapsed
	}
	curr.UpdatedAt = now
	return wsChanged
}

// UpdateProject updates project fields atomically and propagates workspace_path to linked idle sessions.
func (s *Store) UpdateProject(ctx context.Context, id string, patch ProjectPatch) (Project, error) {
	var updated Project
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		curr, err := scanProject(tx.QueryRowContext(ctx, projectSelectSQL+" WHERE id = ?", id))
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("store: load project for update: %w", err)
		}

		wsChanged := applyProjectPatch(&curr, patch, s.nowFn().UTC())

		if _, err := tx.ExecContext(ctx, `
UPDATE projects
SET name = ?, workspace_path = ?, default_preset_id = ?, default_system_prompt = ?,
    default_approval_mode = ?, collapsed = ?, updated_at = ?
WHERE id = ?`,
			curr.Name, curr.WorkspacePath, curr.DefaultPresetID, curr.DefaultSystemPrompt,
			string(curr.DefaultApprovalMode), boolToInt(curr.Collapsed),
			curr.UpdatedAt.UnixMilli(), curr.ID,
		); err != nil {
			return fmt.Errorf("store: update project %s: %w", id, err)
		}
		if wsChanged {
			if _, err := tx.ExecContext(ctx, `
UPDATE sessions SET workspace_path = ?, updated_at = ?
WHERE project_id = ? AND status NOT IN ('running','awaiting_approval')`,
				curr.WorkspacePath, curr.UpdatedAt.UnixMilli(), curr.ID,
			); err != nil {
				return fmt.Errorf("store: propagate workspace_path to project sessions: %w", err)
			}
		}
		updated = curr
		return nil
	})
	if err != nil {
		return Project{}, err
	}
	return updated, nil
}

// ListProjectSessionIDs returns all session IDs belonging to projectID, or ErrNotFound if absent.
func (s *Store) ListProjectSessionIDs(ctx context.Context, projectID string) ([]string, error) {
	var exists int
	if err := s.db.QueryRowContext(ctx, "SELECT 1 FROM projects WHERE id = ?", projectID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: check project %s: %w", projectID, err)
	}
	rows, err := s.db.QueryContext(ctx, "SELECT id FROM sessions WHERE project_id = ? ORDER BY id ASC", projectID)
	if err != nil {
		return nil, fmt.Errorf("store: list project sessions %s: %w", projectID, err)
	}
	defer func() { _ = rows.Close() }()

	ids := make([]string, 0)
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			return nil, fmt.Errorf("store: scan project session id: %w", err)
		}
		ids = append(ids, sid)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate project sessions %s: %w", projectID, err)
	}
	return ids, nil
}

// DeleteProject deletes a project and cascades deletion to all linked sessions inside a transaction.
func (s *Store) DeleteProject(ctx context.Context, id string) (DeleteProjectResult, error) {
	var res DeleteProjectResult
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		var workspacePath string
		if err := tx.QueryRowContext(ctx, "SELECT workspace_path FROM projects WHERE id = ?", id).Scan(&workspacePath); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("store: load project %s for delete: %w", id, err)
		}

		ids, err := loadProjectSessionIDsForDeleteTx(ctx, tx, id)
		if err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE project_id = ?", id); err != nil {
			return fmt.Errorf("store: delete project sessions %s: %w", id, err)
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM projects WHERE id = ?", id); err != nil {
			return fmt.Errorf("store: delete project %s: %w", id, err)
		}

		unref, err := isWorkspaceUnreferencedTx(ctx, tx, workspacePath)
		if err != nil {
			return err
		}
		res = DeleteProjectResult{
			ProjectID:             id,
			WorkspacePath:         workspacePath,
			DeletedSessionIDs:     ids,
			WorkspaceUnreferenced: unref,
		}
		return nil
	})
	if err != nil {
		return DeleteProjectResult{}, err
	}
	return res, nil
}

func loadProjectSessionIDsForDeleteTx(ctx context.Context, tx *sql.Tx, projectID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id, status FROM sessions WHERE project_id = ? ORDER BY id ASC", projectID)
	if err != nil {
		return nil, fmt.Errorf("store: list project sessions for delete: %w", err)
	}
	defer func() { _ = rows.Close() }()

	ids := make([]string, 0)
	for rows.Next() {
		var sid, status string
		if err := rows.Scan(&sid, &status); err != nil {
			return nil, fmt.Errorf("store: scan project session for delete: %w", err)
		}
		if SessionStatus(status) == SessionRunning || SessionStatus(status) == SessionAwaitingApproval {
			return nil, fmt.Errorf("%w: project has active session %s", ErrConflict, sid)
		}
		ids = append(ids, sid)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate project sessions for delete: %w", err)
	}
	return ids, nil
}

func isWorkspaceUnreferencedTx(ctx context.Context, tx *sql.Tx, workspacePath string) (bool, error) {
	if strings.TrimSpace(workspacePath) == "" {
		return false, nil
	}
	var count int
	err := tx.QueryRowContext(ctx, `
SELECT (SELECT COUNT(*) FROM projects WHERE workspace_path = ?)
     + (SELECT COUNT(*) FROM sessions WHERE workspace_path = ?)
     + (SELECT COUNT(*) FROM automations WHERE workspace_path = ? AND deleted_at IS NULL)`,
		workspacePath, workspacePath, workspacePath,
	).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("store: count workspace references: %w", err)
	}
	return count == 0, nil
}

const projectSelectSQL = `
SELECT id, name, workspace_path, default_preset_id, default_system_prompt,
       default_approval_mode, collapsed, created_at, updated_at
FROM projects`

func scanProject(r rowScanner) (Project, error) {
	var (
		p         Project
		mode      string
		collapsed int
		createdMS int64
		updatedMS int64
	)
	if err := r.Scan(
		&p.ID, &p.Name, &p.WorkspacePath, &p.DefaultPresetID, &p.DefaultSystemPrompt,
		&mode, &collapsed, &createdMS, &updatedMS,
	); err != nil {
		return Project{}, err
	}
	p.DefaultApprovalMode = config.ApprovalMode(mode)
	p.Collapsed = collapsed != 0
	p.CreatedAt = timeFromMS(createdMS)
	p.UpdatedAt = timeFromMS(updatedMS)
	return p, nil
}
