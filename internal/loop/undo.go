package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
)

// UndoDriftError reports a SHA-256 hash mismatch between the on-disk file and the recorded edit.
type UndoDriftError struct {
	RelPath        string
	ExpectedSHA256 string
	ActualSHA256   string
}

// Error implements error.
func (e *UndoDriftError) Error() string {
	return fmt.Sprintf("loop: file %q drifted since edit (expected %s, actual %s)", e.RelPath, e.ExpectedSHA256, e.ActualSHA256)
}

// Unwrap supports errors.Is(err, ErrUndoDrift).
func (e *UndoDriftError) Unwrap() error {
	return ErrUndoDrift
}

// UndoResult carries the completed Undo outcome and persistence timestamp.
type UndoResult struct {
	ToolRunID      string
	RelPath        string
	EditAction     store.EditAction
	RestoredBlobID string
	UndoneAt       time.Time
	Forced         bool
}

// UndoToolRun performs hash-checked Undo for a completed edit_file run while ensuring
// the owning session has no active turn and holding both session exclusivity and per-workspace write lock.
func (m *Manager) UndoToolRun(ctx context.Context, toolRunID string, force bool) (UndoResult, error) {
	run, err := m.store.GetToolRun(ctx, toolRunID)
	if err != nil {
		return UndoResult{}, err
	}
	if !m.tryReserveSession(run.SessionID) {
		return UndoResult{}, ErrSessionBusy
	}
	defer m.releaseSession(run.SessionID)

	sess, err := m.validateUndoCandidate(ctx, run)
	if err != nil {
		return UndoResult{}, err
	}

	wsLock := m.workspaceLock(sess.WorkspacePath)
	wsLock.Lock()
	defer wsLock.Unlock()

	res, err := m.executeUndoInJail(ctx, sess, run, force)
	if err != nil {
		return UndoResult{}, err
	}

	undoneAt := m.nowFn().UTC()
	if err := m.store.MarkToolRunUndone(ctx, run.ID, undoneAt); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return UndoResult{}, fmt.Errorf("%w: tool run already undone", ErrUndoUnsupported)
		}
		return UndoResult{}, err
	}

	payload, _ := json.Marshal(map[string]any{
		"tool_run_id": res.ToolRunID,
		"rel_path":    res.RelPath,
		"edit_action": string(res.EditAction),
		"undone_at":   FormatTime(undoneAt),
		"forced":      res.Forced,
	})
	m.hub.Publish(run.SessionID, Event{
		Type:      "tool.undone",
		Payload:   payload,
		Timestamp: undoneAt,
	})

	return UndoResult{
		ToolRunID:      res.ToolRunID,
		RelPath:        res.RelPath,
		EditAction:     res.EditAction,
		RestoredBlobID: res.RestoredBlobID,
		UndoneAt:       undoneAt,
		Forced:         res.Forced,
	}, nil
}

func (m *Manager) validateUndoCandidate(ctx context.Context, run store.ToolRun) (store.Session, error) {
	if run.ToolName != "edit_file" {
		return store.Session{}, fmt.Errorf("%w: %s filesystem changes cannot be undone automatically", ErrUndoUnsupported, run.ToolName)
	}
	if run.Status != store.ToolRunSucceeded || run.UndoneAt != nil || run.EditedPath == nil || run.EditAction == nil {
		return store.Session{}, fmt.Errorf("%w: tool run is not an active succeeded edit", ErrUndoUnsupported)
	}
	sess, err := m.store.GetSession(ctx, run.SessionID)
	if err != nil {
		return store.Session{}, err
	}
	if sess.Status == store.SessionRunning || sess.Status == store.SessionAwaitingApproval {
		return store.Session{}, ErrSessionBusy
	}
	if sess.WorkspacePath == "" {
		return store.Session{}, fmt.Errorf("%w: session has no workspace attached", ErrUndoUnsupported)
	}
	return sess, nil
}

func (m *Manager) executeUndoInJail(ctx context.Context, sess store.Session, run store.ToolRun, force bool) (tools.UndoResult, error) {
	jail, err := sandbox.OpenWorkspaceJail(
		sess.WorkspacePath,
		filepath.Join(m.dataDir, "scratch", sess.ID),
		filepath.Join(m.dataDir, "blobs"),
	)
	if err != nil {
		return tools.UndoResult{}, fmt.Errorf("loop: open workspace jail for undo: %w", err)
	}
	defer func() { _ = jail.Close() }()

	res, err := tools.UndoEdit(ctx, jail, m.store, run, force)
	if err == nil {
		return res, nil
	}
	if drift, ok := errors.AsType[*tools.UndoDriftError](err); ok {
		return tools.UndoResult{}, &UndoDriftError{
			RelPath:        drift.RelPath,
			ExpectedSHA256: drift.ExpectedSHA256,
			ActualSHA256:   drift.ActualSHA256,
		}
	}
	if errors.Is(err, tools.ErrUndoInvalid) {
		return tools.UndoResult{}, fmt.Errorf("%w: %w", ErrUndoUnsupported, err)
	}
	return tools.UndoResult{}, err
}
