package loop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
	"github.com/qwegnai/qwegn-agent/internal/vault"
)

var (
	// ErrWorktreeConflict reports a parent workspace conflict blocking non-forced merge.
	ErrWorktreeConflict = errors.New("loop: worktree merge conflict")
	// ErrNoWorktree reports a merge/diff request on a subagent with no isolated worktree.
	ErrNoWorktree = errors.New("loop: subagent has no isolated worktree")
)

const (
	maxWorktreeUnifiedDiffBytes = 32 * 1024
	outputSchemaRetryMaxSteps   = 2
)

// WorktreeConflictError reports parent workspace conflicts that prevented non-forced merge.
type WorktreeConflictError struct {
	Conflicts []string
}

func (e *WorktreeConflictError) Error() string {
	return fmt.Sprintf("loop: worktree merge conflict on %d path(s): %s", len(e.Conflicts), strings.Join(e.Conflicts, ", "))
}

func (e *WorktreeConflictError) Unwrap() []error {
	return []error{ErrWorktreeConflict, sandbox.ErrWorktreeConflict}
}

type childTurnOpts struct {
	prompt       string
	maxSteps     int
	allowedTools []string
	forkedPrefix bool
	outputSchema json.RawMessage
	unattended   bool
	autopilot    bool
	grants       []store.SessionAllowRule
}

func (c *subagentCoordinator) prepareChildWorkspaceAndSession(
	ctx context.Context,
	parentSess store.Session,
	spec tools.DelegateTaskSpec,
	runID string,
	childMode config.ApprovalMode,
) (childSession store.Session, worktreeDir string, err error) {
	wsPath := parentSess.WorkspacePath
	if spec.WorkspaceMode == "worktree" {
		if strings.TrimSpace(parentSess.WorkspacePath) == "" {
			return store.Session{}, "", errors.New("delegate_task: workspace='worktree' requires an attached parent workspace")
		}
		wtDir, wtErr := sandbox.CreateIsolatedWorkspace(ctx, parentSess.WorkspacePath, parentSess.ID, runID)
		if wtErr != nil {
			return store.Session{}, "", wtErr
		}
		wsPath = wtDir
		worktreeDir = wtDir
	}

	sysPrompt := subagentSystemPrompt(spec.Role)
	cacheSalt := ""
	if spec.Fork {
		sysPrompt = parentSess.SystemPrompt
		cacheSalt = parentSess.CacheSalt
	} else if parentSess.CacheSalt != "" {
		cacheSalt = parentSess.CacheSalt + ":role:" + string(spec.Role)
	}

	childSess, err := c.mgr.store.CreateSession(ctx, store.Session{
		ParentSessionID: &parentSess.ID,
		Title:           fmt.Sprintf("[%s] %s", spec.Role, truncateUTF8Bytes(spec.Goal, 48)),
		WorkspacePath:   wsPath,
		ApprovalMode:    childMode,
		ModelID:         parentSess.ModelID,
		PresetID:        parentSess.PresetID,
		SystemPrompt:    sysPrompt,
		ParamsJSON:      parentSess.ParamsJSON,
		CacheSalt:       cacheSalt,
	})
	if err != nil {
		if worktreeDir != "" {
			_ = sandbox.RemoveIsolatedWorkspace(worktreeDir)
		}
		return store.Session{}, "", err
	}

	if spec.Fork {
		if _, cloneErr := c.mgr.store.CloneActiveMessages(ctx, parentSess.ID, childSess.ID); cloneErr != nil {
			if worktreeDir != "" {
				_ = sandbox.RemoveIsolatedWorkspace(worktreeDir)
			}
			return store.Session{}, "", cloneErr
		}
	}
	return childSess, worktreeDir, nil
}

func (c *subagentCoordinator) enforceOutputSchema(
	childCtx context.Context,
	parentSessionID string,
	agentRun store.AgentRun,
	lastText string,
	opts childTurnOpts,
) store.AgentRun {
	norm, err := tools.ValidateOutputAgainstSchema(opts.outputSchema, lastText)
	if err == nil {
		return c.storeNormalizedSchemaSummary(agentRun, norm)
	}
	retryPrompt := fmt.Sprintf(
		"Your previous response did not match output_schema (%s). Return ONLY valid JSON matching the required schema with no surrounding commentary.",
		err.Error(),
	)
	if _, _, pErr := c.mgr.persistUserTurn(childCtx, agentRun.ChildSessionID, TurnRequest{Content: retryPrompt}); pErr != nil {
		return c.markSchemaValidationFailed(agentRun, err)
	}

	c.mgr.emitSubagentProgress(parentSessionID, agentRun.ID, agentRun.StepsUsed+1, agentRun.StepsUsed+outputSchemaRetryMaxSteps)
	turnCtx, turnCancel := context.WithCancel(childCtx)
	retryRun := &activeRun{
		turnID:          store.NewID(),
		sessionID:       agentRun.ChildSessionID,
		parentSessionID: parentSessionID,
		subagentRunID:   agentRun.ID,
		subagentRole:    agentRun.Role,
		subagentDepth:   agentRun.Depth,
		forkedPrefix:    opts.forkedPrefix,
		allowedTools:    slices.Clone(opts.allowedTools),
		unattended:      opts.unattended,
		autopilot:       opts.autopilot,
		grants:          slices.Clone(opts.grants),
		redactor:        vault.NewSessionRedactor(),
		cancel:          turnCancel,
		done:            make(chan struct{}),
		startedAt:       c.mgr.nowFn().UTC(),
	}
	// Inherit the parent's remaining token delta budget (schema-retry turn).
	inheritParentTokenCaps(c.mgr, parentSessionID, retryRun)
	if childSess, err := c.mgr.store.GetSession(childCtx, agentRun.ChildSessionID); err == nil {
		retryRun.tokenBaseIn = childSess.TokensInput
		retryRun.tokenBaseOut = childSess.TokensOutput
	}
	defer retryRun.redactor.Clear()
	c.mgr.mu.Lock()
	c.mgr.activeRuns[agentRun.ChildSessionID] = retryRun
	c.mgr.mu.Unlock()

	c.mgr.executeTurn(turnCtx, retryRun, retryPrompt, outputSchemaRetryMaxSteps)

	updated, retryText := c.collectChildOutcomeWithText(childCtx, agentRun)
	if updated.Status != store.AgentRunSucceeded {
		return updated
	}
	retryNorm, retryErr := tools.ValidateOutputAgainstSchema(opts.outputSchema, retryText)
	if retryErr != nil {
		return c.markSchemaValidationFailed(updated, retryErr)
	}
	return c.storeNormalizedSchemaSummary(updated, retryNorm)
}

func (c *subagentCoordinator) storeNormalizedSchemaSummary(run store.AgentRun, norm string) store.AgentRun {
	if len(norm) > maxSubagentSummaryBytes && c.mgr.store != nil {
		if b, err := c.mgr.store.PutBlob(context.Background(), store.BlobPurposeToolOutput, "application/json", "subagent_output.json", []byte(norm)); err == nil {
			run.OutputBlobID = &b.SHA256
		}
	}
	summary := truncateUTF8Bytes(norm, maxSubagentSummaryBytes)
	run.OutputSummary = &summary
	return run
}

func (c *subagentCoordinator) markSchemaValidationFailed(run store.AgentRun, valErr error) store.AgentRun {
	msg := "output_schema validation failed: " + valErr.Error()
	run.Status = store.AgentRunFailed
	run.ErrorText = &msg
	return run
}

func (c *subagentCoordinator) finalizeWorktreeRun(run store.AgentRun, appendSummary bool) store.AgentRun {
	if run.WorktreePath == "" {
		return run
	}
	diff, err := sandbox.DiffIsolatedWorkspace(run.WorktreePath)
	if err != nil {
		return run
	}
	if !diff.HasChanges() {
		_ = sandbox.RemoveIsolatedWorkspace(run.WorktreePath)
		run.WorktreePath = ""
		return run
	}
	if !appendSummary {
		return run
	}
	note := fmt.Sprintf("[Worktree Changes: %d created, %d modified, %d deleted — %s]",
		len(diff.Created), len(diff.Modified), len(diff.Deleted), strings.Join(diff.ChangedFiles(), ", "))
	combined := note
	if run.OutputSummary != nil && strings.TrimSpace(*run.OutputSummary) != "" {
		combined = strings.TrimSpace(*run.OutputSummary) + "\n\n" + note
	}
	if unified := buildCombinedUnifiedDiff(diff); unified != "" {
		combined += "\n" + unified
	}
	if len(combined) > maxSubagentSummaryBytes && c.mgr.store != nil {
		if b, bErr := c.mgr.store.PutBlob(context.Background(), store.BlobPurposeToolOutput, "text/plain; charset=utf-8", "subagent_diff.patch", []byte(combined)); bErr == nil {
			run.OutputBlobID = &b.SHA256
		}
	}
	summary := truncateUTF8Bytes(combined, maxSubagentSummaryBytes)
	run.OutputSummary = &summary
	return run
}

func (c *subagentCoordinator) handleSteer(parentSessionID, subagentID, message string) (tools.DelegateTaskResult, error) {
	c.mu.Lock()
	ex := c.byRunID[subagentID]
	c.mu.Unlock()
	if ex == nil || ex.parentSessionID != parentSessionID {
		return tools.DelegateTaskResult{}, fmt.Errorf("delegate_task: subagent %q is not actively running; use action='continue' instead", subagentID)
	}

	c.mgr.mu.Lock()
	childRun := c.mgr.activeRuns[ex.childSessionID]
	c.mgr.mu.Unlock()
	if childRun == nil {
		return tools.DelegateTaskResult{}, fmt.Errorf("delegate_task: subagent %q has no active turn; use action='continue' instead", subagentID)
	}

	childRun.pushSteer("[Parent Steering] " + message)
	c.mgr.emitSubagentProgress(parentSessionID, subagentID, childRun.snapshot().Step, 0)

	run, err := c.mgr.store.GetAgentRun(context.Background(), subagentID)
	if err != nil {
		return tools.DelegateTaskResult{}, err
	}
	return tools.DelegateTaskResult{
		Action:  "steer",
		GroupID: run.GroupID,
		Steered: true,
		Runs:    []tools.DelegateRunSummary{toDelegateRunSummary(run)},
	}, nil
}

func (c *subagentCoordinator) handleMerge(ctx context.Context, parentSessionID, subagentID string, force bool) (tools.DelegateTaskResult, error) {
	run, err := c.mgr.store.GetAgentRun(ctx, subagentID)
	if err != nil {
		return tools.DelegateTaskResult{}, err
	}
	if run.ParentSessionID != parentSessionID {
		return tools.DelegateTaskResult{}, ErrSubagentNotFound
	}
	updated, merged, err := c.mgr.MergeSubagent(ctx, subagentID, force)
	if err != nil {
		return tools.DelegateTaskResult{}, err
	}
	return tools.DelegateTaskResult{
		Action:  "merge",
		GroupID: updated.GroupID,
		Merged: &tools.DelegateMergeSummary{
			Created:  merged.Created,
			Modified: merged.Modified,
			Deleted:  merged.Deleted,
		},
		Runs: []tools.DelegateRunSummary{toDelegateRunSummary(updated)},
	}, nil
}

func (c *subagentCoordinator) handleDiscard(ctx context.Context, parentSessionID, subagentID string) (tools.DelegateTaskResult, error) {
	run, err := c.mgr.store.GetAgentRun(ctx, subagentID)
	if err != nil {
		return tools.DelegateTaskResult{}, err
	}
	if run.ParentSessionID != parentSessionID {
		return tools.DelegateTaskResult{}, ErrSubagentNotFound
	}
	updated, err := c.mgr.DiscardSubagent(ctx, subagentID)
	if err != nil {
		return tools.DelegateTaskResult{}, err
	}
	return tools.DelegateTaskResult{
		Action:  "discard",
		GroupID: updated.GroupID,
		Runs:    []tools.DelegateRunSummary{toDelegateRunSummary(updated)},
	}, nil
}

// MergeSubagent applies an isolated worktree subagent's changes into its parent workspace safely.
func (m *Manager) MergeSubagent(ctx context.Context, runID string, force bool) (store.AgentRun, SubagentMergeDTO, error) {
	run, err := m.store.GetAgentRun(ctx, runID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.AgentRun{}, SubagentMergeDTO{}, ErrSubagentNotFound
		}
		return store.AgentRun{}, SubagentMergeDTO{}, err
	}
	if run.Status == store.AgentRunQueued || run.Status == store.AgentRunRunning {
		return store.AgentRun{}, SubagentMergeDTO{}, ErrSessionBusy
	}
	if strings.TrimSpace(run.WorktreePath) == "" {
		return store.AgentRun{}, SubagentMergeDTO{}, ErrNoWorktree
	}
	parentSess, err := m.store.GetSession(ctx, run.ParentSessionID)
	if err != nil {
		return store.AgentRun{}, SubagentMergeDTO{}, err
	}
	if strings.TrimSpace(parentSess.WorkspacePath) == "" {
		return store.AgentRun{}, SubagentMergeDTO{}, tools.ErrNoWorkspace
	}

	wsLock := m.workspaceLock(parentSess.WorkspacePath)
	wsLock.Lock()
	merged, err := sandbox.MergeIsolatedWorkspace(parentSess.WorkspacePath, run.WorktreePath, force)
	wsLock.Unlock()
	if err != nil {
		if wce, ok := errors.AsType[*sandbox.WorktreeConflictError](err); ok {
			return store.AgentRun{}, SubagentMergeDTO{}, &WorktreeConflictError{Conflicts: wce.Conflicts}
		}
		return store.AgentRun{}, SubagentMergeDTO{}, err
	}

	run.WorktreePath = ""
	if err := m.store.UpdateAgentRun(ctx, run); err != nil {
		return store.AgentRun{}, SubagentMergeDTO{}, err
	}
	m.subagents.emitSubagentCompleted(run.ParentSessionID, run)
	return run, SubagentMergeDTO{
		Created:  nonNilStrings(merged.Created),
		Modified: nonNilStrings(merged.Modified),
		Deleted:  nonNilStrings(merged.Deleted),
	}, nil
}

// DiscardSubagent deletes an isolated worktree subagent's unmerged clone without touching the parent workspace.
func (m *Manager) DiscardSubagent(ctx context.Context, runID string) (store.AgentRun, error) {
	run, err := m.store.GetAgentRun(ctx, runID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.AgentRun{}, ErrSubagentNotFound
		}
		return store.AgentRun{}, err
	}
	if run.Status == store.AgentRunQueued || run.Status == store.AgentRunRunning {
		return store.AgentRun{}, ErrSessionBusy
	}
	if run.WorktreePath != "" {
		if err := sandbox.RemoveIsolatedWorkspace(run.WorktreePath); err != nil {
			return store.AgentRun{}, err
		}
		run.WorktreePath = ""
		if err := m.store.UpdateAgentRun(ctx, run); err != nil {
			return store.AgentRun{}, err
		}
	}
	m.subagents.emitSubagentCompleted(run.ParentSessionID, run)
	return run, nil
}

// SubagentDiff returns the changed files and bounded unified diff for a worktree subagent run.
func (m *Manager) SubagentDiff(ctx context.Context, runID string) (SubagentDiffDTO, error) {
	run, err := m.store.GetAgentRun(ctx, runID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return SubagentDiffDTO{}, ErrSubagentNotFound
		}
		return SubagentDiffDTO{}, err
	}
	if strings.TrimSpace(run.WorktreePath) == "" {
		return SubagentDiffDTO{
			SubagentID: runID,
			Created:    []string{},
			Modified:   []string{},
			Deleted:    []string{},
		}, nil
	}
	diff, err := sandbox.DiffIsolatedWorkspace(run.WorktreePath)
	if err != nil {
		return SubagentDiffDTO{}, err
	}
	return SubagentDiffDTO{
		SubagentID:  runID,
		Created:     nonNilStrings(diff.Created),
		Modified:    nonNilStrings(diff.Modified),
		Deleted:     nonNilStrings(diff.Deleted),
		DiffUnified: buildCombinedUnifiedDiff(diff),
	}, nil
}

func buildCombinedUnifiedDiff(diff sandbox.WorkspaceDiff) string {
	var sb strings.Builder
	for _, ch := range diff.Changes {
		patch := formatWorktreeChangePatch(ch)
		if patch == "" {
			continue
		}
		if sb.Len()+len(patch) > maxWorktreeUnifiedDiffBytes {
			remain := max(0, maxWorktreeUnifiedDiffBytes-sb.Len()-48)
			if remain > 0 {
				sb.WriteString(truncateUTF8Bytes(patch, remain))
			}
			sb.WriteString("\n... [diff truncated at 32 KiB]\n")
			break
		}
		sb.WriteString(patch)
	}
	return sb.String()
}

func formatWorktreeChangePatch(ch sandbox.WorkspaceFileChange) string {
	switch ch.Action {
	case "create":
		if len(ch.NewBytes) > 0 {
			return tools.UnifiedDiff(ch.RelPath, "", string(ch.NewBytes))
		}
		return fmt.Sprintf("--- /dev/null\n+++ b/%s\n@@ created binary/large file @@\n", ch.RelPath)
	case "delete":
		if len(ch.BaseBytes) > 0 {
			return tools.UnifiedDiff(ch.RelPath, string(ch.BaseBytes), "")
		}
		return fmt.Sprintf("--- a/%s\n+++ /dev/null\n@@ deleted file @@\n", ch.RelPath)
	case "modify":
		if len(ch.BaseBytes) > 0 || len(ch.NewBytes) > 0 {
			return tools.UnifiedDiff(ch.RelPath, string(ch.BaseBytes), string(ch.NewBytes))
		}
		return fmt.Sprintf("--- a/%s\n+++ b/%s\n@@ modified binary/large file @@\n", ch.RelPath, ch.RelPath)
	default:
		return ""
	}
}

func appendPromptSchemaSection(sb *strings.Builder, fork bool, role store.AgentRole, outputSchema json.RawMessage) {
	if fork {
		sb.WriteString("Role instruction: ")
		sb.WriteString(subagentSystemPrompt(role))
		sb.WriteString("\n\n")
	}
	if len(bytes.TrimSpace(outputSchema)) > 0 {
		sb.WriteString("\n\n[Required Output JSON Schema]\nReturn ONLY valid JSON matching:\n")
		sb.Write(bytes.TrimSpace(outputSchema))
	}
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
