package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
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
	vScope, _, _ := config.ClassifyVirtualPath(*run.EditedPath)
	if vScope == config.VirtualNone && sess.WorkspacePath == "" {
		return store.Session{}, fmt.Errorf("%w: session has no workspace attached", ErrUndoUnsupported)
	}
	return sess, nil
}

func (m *Manager) executeUndoInJail(ctx context.Context, sess store.Session, run store.ToolRun, force bool) (tools.UndoResult, error) {
	rootID, artDir, _ := m.SessionArtifactPaths(ctx, sess)
	bundle, err := OpenSessionJailBundleForArtifacts(
		sess.WorkspacePath,
		sess.ID,
		artDir,
		filepath.Join(m.dataDir, "scratch", sess.ID, "work"),
		m.dataDir,
		m.settings.Get(),
		sess.ParamsJSON,
		false,
	)
	if err != nil {
		return tools.UndoResult{}, fmt.Errorf("loop: open workspace jail for undo: %w", err)
	}
	defer func() { _ = bundle.Jail.Close() }()

	res, err := tools.UndoEdit(ctx, bundle.Jail, m.store, run, force)
	if err == nil {
		if run.EditedPath != nil {
			if sc, _, _ := config.ClassifyVirtualPath(*run.EditedPath); sc == config.VirtualArtifacts {
				m.ReconcileSessionArtifacts(ctx, rootID, nil)
			}
		}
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

// UndoTurnResult summarizes a reverted last user request and its associated turn messages/edits.
type UndoTurnResult struct {
	RemovedMessages     int
	UndoneUserMessageID string
	RestoredPrompt      string
	RestoredContextRefs []ContextRef
	RevertedFiles       []string
}

// UndoLastTurn reverts any undoable file edits from the last user turn and deletes
// messages from that user request onward, returning the prompt text to refill the composer.
func (m *Manager) UndoLastTurn(ctx context.Context, sessionID string, force bool) (UndoTurnResult, error) {
	if !m.tryReserveSession(sessionID) {
		return UndoTurnResult{}, ErrSessionBusy
	}
	defer m.releaseSession(sessionID)

	sess, err := m.store.GetSession(ctx, sessionID)
	if err != nil {
		return UndoTurnResult{}, err
	}
	if sess.Status == store.SessionRunning || sess.Status == store.SessionAwaitingApproval {
		return UndoTurnResult{}, ErrSessionBusy
	}

	msgs, partsByMsg, err := m.store.ListMessages(ctx, sessionID)
	if err != nil {
		return UndoTurnResult{}, err
	}
	lastUserIdx := findLastUserMessageIndex(msgs)
	if lastUserIdx < 0 {
		return UndoTurnResult{}, fmt.Errorf("%w: no user request to undo", ErrUndoUnsupported)
	}

	lastUser := msgs[lastUserIdx]
	promptText, refs := extractUserPromptAndRefs(partsByMsg[lastUser.ID])

	revertedFiles, err := m.revertTurnEdits(ctx, sess, msgs[lastUserIdx:], force)
	if err != nil {
		return UndoTurnResult{}, err
	}

	removed, err := m.store.DeleteMessagesFromSeq(ctx, sessionID, lastUser.Seq)
	if err != nil {
		return UndoTurnResult{}, err
	}

	now := m.nowFn().UTC()
	payload, _ := json.Marshal(map[string]any{
		"undone_user_message_id": lastUser.ID,
		"removed_messages":       removed,
		"reverted_files":         revertedFiles,
	})
	m.hub.Publish(sessionID, Event{
		Type:      "turn.undone",
		Payload:   payload,
		Timestamp: now,
	})

	return UndoTurnResult{
		RemovedMessages:     removed,
		UndoneUserMessageID: lastUser.ID,
		RestoredPrompt:      promptText,
		RestoredContextRefs: refs,
		RevertedFiles:       revertedFiles,
	}, nil
}

func findLastUserMessageIndex(msgs []store.Message) int {
	for i, msg := range slices.Backward(msgs) {
		if msg.Role == store.RoleUser {
			return i
		}
	}
	return -1
}

func (m *Manager) revertTurnEdits(ctx context.Context, sess store.Session, turnMsgs []store.Message, force bool) ([]string, error) {
	runs, err := m.store.ListToolRuns(ctx, sess.ID)
	if err != nil {
		return nil, err
	}
	undoCandidates := collectTurnEditRuns(runs, turnMsgs)
	revertedFiles := make([]string, 0, len(undoCandidates))
	if len(undoCandidates) == 0 {
		return revertedFiles, nil
	}
	if sess.WorkspacePath == "" {
		for _, r := range undoCandidates {
			if r.EditedPath == nil {
				return nil, fmt.Errorf("%w: session has no workspace attached", ErrUndoUnsupported)
			}
			if sc, _, _ := config.ClassifyVirtualPath(*r.EditedPath); sc == config.VirtualNone {
				return nil, fmt.Errorf("%w: session has no workspace attached", ErrUndoUnsupported)
			}
		}
	} else {
		wsLock := m.workspaceLock(sess.WorkspacePath)
		wsLock.Lock()
		defer wsLock.Unlock()
	}
	for _, r := range slices.Backward(undoCandidates) {
		res, uErr := m.executeUndoInJail(ctx, sess, r, force)
		if uErr != nil {
			return nil, uErr
		}
		_ = m.store.MarkToolRunUndone(ctx, r.ID, m.nowFn().UTC())
		revertedFiles = append(revertedFiles, res.RelPath)
	}
	return revertedFiles, nil
}

func collectTurnEditRuns(runs []store.ToolRun, turnMsgs []store.Message) []store.ToolRun {
	turnMsgIDs := make(map[string]bool, len(turnMsgs))
	for _, msg := range turnMsgs {
		turnMsgIDs[msg.ID] = true
	}
	var candidates []store.ToolRun
	for _, r := range runs {
		if turnMsgIDs[r.MessageID] && r.ToolName == "edit_file" && r.Status == store.ToolRunSucceeded && r.UndoneAt == nil && r.EditedPath != nil && r.EditAction != nil {
			candidates = append(candidates, r)
		}
	}
	return candidates
}

func extractUserPromptAndRefs(parts []store.MessagePart) (string, []ContextRef) {
	var textParts []string
	refs := make([]ContextRef, 0)
	for _, p := range parts {
		if p.Kind != store.PartText {
			continue
		}
		if p.TextBody != nil && *p.TextBody != "" {
			textParts = append(textParts, *p.TextBody)
		}
		if p.PayloadJSON != nil && *p.PayloadJSON != "" {
			var payload userPartPayload
			if json.Unmarshal([]byte(*p.PayloadJSON), &payload) == nil && len(payload.ContextRefs) > 0 {
				refs = append(refs, payload.ContextRefs...)
			}
		}
	}
	return strings.Join(textParts, "\n"), refs
}
