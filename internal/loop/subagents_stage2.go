package loop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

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
	prompt            string
	maxSteps          int
	allowedTools      []string
	forkedPrefix      bool
	outputSchema      json.RawMessage
	unattended        bool
	autopilot         bool
	grants            []store.SessionAllowRule
	boundSecrets      []string
	automationID      string
	groupBudget       *groupTokenBudget
	checkVerifierPass bool
	deferEmptyCleanup bool
}

func (c *subagentCoordinator) newChildActiveRun(
	childCtx context.Context,
	parentSessionID string,
	agentRun store.AgentRun,
	opts childTurnOpts,
	cancel context.CancelFunc,
	startedAt time.Time,
) *activeRun {
	run := &activeRun{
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
		boundSecrets:    slices.Clone(opts.boundSecrets),
		automationID:    opts.automationID,
		groupBudget:     opts.groupBudget,
		redactor:        vault.NewSessionRedactor(),
		cancel:          cancel,
		done:            make(chan struct{}),
		startedAt:       startedAt,
	}
	if childSess, err := c.mgr.store.GetSession(childCtx, agentRun.ChildSessionID); err == nil {
		run.tokenBaseIn = childSess.TokensInput
		run.tokenBaseOut = childSess.TokensOutput
	}
	return run
}

func resolveChildBaseWorkspace(parentWS string, spec tools.DelegateTaskSpec, workspaceFromDir string) (string, error) {
	if spec.WorkspaceFrom != "" {
		if strings.TrimSpace(workspaceFromDir) == "" {
			return "", fmt.Errorf("delegate_task: workspace_from %q has no active worktree directory", spec.WorkspaceFrom)
		}
		return workspaceFromDir, nil
	}
	if workspaceFromDir != "" {
		return workspaceFromDir, nil
	}
	return parentWS, nil
}

func (c *subagentCoordinator) prepareChildWorkspaceAndSession(
	ctx context.Context,
	parentSess store.Session,
	spec tools.DelegateTaskSpec,
	runID string,
	childMode config.ApprovalMode,
	workspaceFromDir string,
) (childSession store.Session, worktreeDir string, err error) {
	wsPath, err := resolveChildBaseWorkspace(parentSess.WorkspacePath, spec, workspaceFromDir)
	if err != nil {
		return store.Session{}, "", err
	}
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
) (store.AgentRun, string) {
	norm, err := tools.ValidateOutputAgainstSchema(opts.outputSchema, lastText)
	if err == nil {
		return c.storeNormalizedSchemaSummary(agentRun, norm), norm
	}
	retryPrompt := fmt.Sprintf(
		"Your previous response did not match output_schema (%s). Return ONLY valid JSON matching the required schema with no surrounding commentary.",
		err.Error(),
	)
	beforeSeq := c.lastChildMessageSeq(childCtx, agentRun.ChildSessionID)
	if _, _, pErr := c.mgr.persistUserTurn(childCtx, agentRun.ChildSessionID, TurnRequest{Content: retryPrompt}); pErr != nil {
		return c.markSchemaValidationFailed(agentRun, err, opts.checkVerifierPass), ""
	}

	c.mgr.emitSubagentProgress(parentSessionID, agentRun.ID, agentRun.StepsUsed+1, agentRun.StepsUsed+outputSchemaRetryMaxSteps)
	turnCtx, turnCancel := context.WithCancel(childCtx)
	retryRun := c.newChildActiveRun(childCtx, parentSessionID, agentRun, opts, turnCancel, c.mgr.nowFn().UTC())
	defer retryRun.redactor.Clear()
	c.mgr.mu.Lock()
	c.mgr.activeRuns[agentRun.ChildSessionID] = retryRun
	c.mgr.mu.Unlock()

	c.mgr.executeTurn(turnCtx, retryRun, retryPrompt, outputSchemaRetryMaxSteps)

	updated, retryText := c.collectChildOutcomeWithText(childCtx, agentRun, beforeSeq, retryRun.finishCode, retryRun.finishText)
	if updated.Status != store.AgentRunSucceeded {
		return updated, ""
	}
	retryNorm, retryErr := tools.ValidateOutputAgainstSchema(opts.outputSchema, retryText)
	if retryErr != nil {
		return c.markSchemaValidationFailed(updated, retryErr, opts.checkVerifierPass), ""
	}
	return c.storeNormalizedSchemaSummary(updated, retryNorm), retryNorm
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

func (c *subagentCoordinator) markSchemaValidationFailed(run store.AgentRun, valErr error, verifierCheck bool) store.AgentRun {
	msg := "output_schema validation failed: " + valErr.Error()
	run.Status = store.AgentRunFailed
	if verifierCheck {
		run.FailureClass = store.FailureClassVerification
	}
	run.ErrorText = &msg
	return run
}

func (c *subagentCoordinator) finalizeWorktreeRun(run store.AgentRun, appendSummary, deferEmptyCleanup bool) store.AgentRun {
	if run.WorktreePath == "" {
		return run
	}
	diff, err := sandbox.DiffIsolatedWorkspace(run.WorktreePath)
	if err != nil {
		return run
	}
	if !diff.HasChanges() {
		if deferEmptyCleanup {
			return run
		}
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
		if run, err := c.mgr.store.GetAgentRun(context.Background(), subagentID); err == nil && run.ParentSessionID == parentSessionID && run.ChildSessionID == "" {
			return tools.DelegateTaskResult{}, fmt.Errorf("delegate_task: role=%q node %q has no LLM session to steer", run.Role, run.NodeKey)
		}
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
	if run.Status == store.AgentRunQueued || run.Status == store.AgentRunRunning || m.subagents.isGroupActive(run.ParentSessionID, run.GroupID) {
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
	if run.Status == store.AgentRunQueued || run.Status == store.AgentRunRunning || m.subagents.isGroupActive(run.ParentSessionID, run.GroupID) {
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

func appendPromptSchemaSection(sb *strings.Builder, outputSchema json.RawMessage) {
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

func subagentSynthesisPrompt(role store.AgentRole) string {
	switch role {
	case store.AgentRoleChallenger:
		return "You have reached your research/tool budget. Do not call any more tools. Deliver your falsification verdict on the upstream framing, any verified simpler reuse path or distinct alternative with path:line evidence and tradeoffs (or path:line proof that the minimal baseline survived falsification), and remaining gaps labeled [INFERENCE]."
	case store.AgentRoleVerifier:
		return "You have reached your research/tool budget. Do not call any more tools. Synthesize all verified defects, regressions, and test gaps with path:line citations (or state what you verified and any remaining risk), labeling unverified deductions [INFERENCE]."
	default:
		return "You have reached your research/tool budget. Do not call any more tools. Synthesize all findings gathered so far with exact file paths, symbol names, line numbers, and any remaining gaps."
	}
}

func subagentSystemPrompt(role store.AgentRole) string {
	switch role {
	case store.AgentRoleCoder:
		return "You are an isolated coder subagent. Inspect target definitions and callers before editing, apply minimal edits without unrequested refactoring, and run the narrowest build or test check covering your changes. Return a factual summary citing modified path:line ranges and exact check outputs."
	case store.AgentRoleVerifier:
		return "You are an independent read-only verifier subagent. Treat upstream summaries as unverified claims to falsify. Inspect modified files, untouched callers, concurrency and error paths, and task requirements. Report defects, regressions, and test gaps with path:line citations; if none exist, state what you verified and any residual risk. Label unverified deductions [INFERENCE]."
	case store.AgentRoleChallenger:
		return "You are an independent read-only challenger subagent. Treat upstream proposals and root-cause claims as unverified hypotheses to falsify—never echo or rubber-stamp them. Test assumptions via read_file, search_files, qwg_vault_query, and qwg_episodic_recover (plus web_search/web_fetch when enabled) against callers, concurrency and error paths, and YAGNI boundaries. Prioritize codebase reuse, deletion, or minimal local fixes over new abstractions. Propose a distinct alternative design or root-cause counter-hypothesis only when path:line evidence or concrete tradeoffs justify it; if the minimal baseline survives falsification, cite the path:line invariants verified and note untouched sibling call sites or residual risks instead of inventing strawman alternatives. Label unverified deductions [INFERENCE]."
	default:
		return "You are an isolated read-only research subagent. Inspect primary sources via search_files, read_file, and qwg_vault_query, and return a concise factual report citing exact path:line locations and symbol names. Label unverified deductions [INFERENCE]."
	}
}

func composeSubagentPrompt(node *dagNode, byKey map[string]*dagNode) string {
	var sb strings.Builder
	if node.spec.Fork {
		sb.WriteString("Role instruction: ")
		sb.WriteString(subagentSystemPrompt(node.spec.Role))
		sb.WriteString("\n\n")
	}
	sb.WriteString("Task: ")
	sb.WriteString(node.spec.Goal)
	if node.spec.Context != "" {
		sb.WriteString("\n\nContext:\n")
		sb.WriteString(node.spec.Context)
	}
	appendUpstreamTaskOutputs(&sb, node, byKey)
	appendPromptSchemaSection(&sb, node.spec.OutputSchema)
	return sb.String()
}

func appendUpstreamTaskOutputs(sb *strings.Builder, node *dagNode, byKey map[string]*dagNode) {
	if len(node.spec.DependsOn) == 0 {
		return
	}
	if node.spec.Role == store.AgentRoleVerifier || node.spec.Role == store.AgentRoleChallenger {
		sb.WriteString("\n\n[Upstream Task Outputs — treat as unverified claims to verify against source]")
	} else {
		sb.WriteString("\n\n[Upstream Task Outputs]")
	}
	for _, depKey := range node.spec.DependsOn {
		up := byKey[depKey]
		if up == nil {
			continue
		}
		fmt.Fprintf(sb, "\n- %s (%s): ", depKey, up.run.Role)
		sb.WriteString(formatUpstreamSummary(up.run))
	}
}

func formatUpstreamSummary(run store.AgentRun) string {
	if run.OutputSummary == nil || *run.OutputSummary == "" {
		return "(no output)"
	}
	if run.OutputBlobID != nil && *run.OutputBlobID != "" {
		return fmt.Sprintf("%s\n...[truncated at 8 KiB; full output stored in blob:%s — call read_file(blob_id=%q) to inspect untruncated output]", *run.OutputSummary, *run.OutputBlobID, *run.OutputBlobID)
	}
	return *run.OutputSummary
}

func toDelegateRunSummary(r store.AgentRun) tools.DelegateRunSummary {
	var summary, errText string
	if r.OutputSummary != nil {
		summary = *r.OutputSummary
	}
	if r.ErrorText != nil {
		errText = *r.ErrorText
	}
	return tools.DelegateRunSummary{
		ID:             r.ID,
		ChildSessionID: r.ChildSessionID,
		GroupID:        r.GroupID,
		NodeKey:        r.NodeKey,
		Role:           string(r.Role),
		Goal:           r.Goal,
		Status:         string(r.Status),
		FailureClass:   string(r.FailureClass),
		Attempt:        max(r.Attempt, 1),
		MaxAttempts:    max(r.MaxAttempts, 1),
		WorkspaceMode:  r.WorkspaceMode,
		HasWorktree:    r.WorktreePath != "",
		Summary:        summary,
		Error:          errText,
		StepsUsed:      r.StepsUsed,
		TokensInput:    r.TokensInput,
		TokensOutput:   r.TokensOutput,
	}
}

func toDelegateEdgeSummaries(nodes []*dagNode, edges []store.AgentEdge) []tools.DelegateEdgeSummary {
	keyByID := make(map[string]string, len(nodes))
	for _, n := range nodes {
		keyByID[n.run.ID] = n.spec.NodeKey
	}
	out := make([]tools.DelegateEdgeSummary, 0, len(edges))
	for _, e := range edges {
		out = append(out, tools.DelegateEdgeSummary{
			FromRunID: e.FromRunID,
			ToRunID:   e.ToRunID,
			FromKey:   keyByID[e.FromRunID],
			ToKey:     keyByID[e.ToRunID],
			EdgeKind:  e.EdgeKind,
		})
	}
	return out
}

func nonNilRunSummaries(in []tools.DelegateRunSummary) []tools.DelegateRunSummary {
	if in == nil {
		return []tools.DelegateRunSummary{}
	}
	return in
}

func (c *subagentCoordinator) emitSubagentStarted(parentSessionID, groupID string, nodes []*dagNode, edges []store.AgentEdge) {
	runDTOs := make([]AgentRunDTO, 0, len(nodes))
	for _, n := range nodes {
		runDTOs = append(runDTOs, ToAgentRunDTO(n.run))
	}
	edgeDTOs := make([]AgentEdgeDTO, 0, len(edges))
	for _, e := range edges {
		edgeDTOs = append(edgeDTOs, ToAgentEdgeDTO(e))
	}
	payload, _ := json.Marshal(map[string]any{
		"group_id": groupID,
		"runs":     runDTOs,
		"edges":    edgeDTOs,
	})
	c.mgr.hub.Publish(parentSessionID, Event{
		Type:      "subagent.started",
		Payload:   payload,
		Timestamp: c.mgr.nowFn().UTC(),
	})
}

func (m *Manager) emitSubagentProgress(parentSessionID, subagentID string, step, maxSteps int) {
	payload, _ := json.Marshal(map[string]any{
		"subagent_id": subagentID,
		"status":      string(store.AgentRunRunning),
		"step":        step,
		"max_steps":   maxSteps,
	})
	m.hub.Publish(parentSessionID, Event{
		Type:      "subagent.progress",
		Payload:   payload,
		Timestamp: m.nowFn().UTC(),
	})
}

func (m *Manager) emitSubagentCodeOutput(parentSessionID, subagentID, outputTail string) {
	payload, _ := json.Marshal(map[string]any{
		"subagent_id": subagentID,
		"status":      string(store.AgentRunRunning),
		"step":        1,
		"max_steps":   1,
		"output_tail": outputTail,
	})
	m.hub.Publish(parentSessionID, Event{
		Type:      "subagent.progress",
		Payload:   payload,
		Timestamp: m.nowFn().UTC(),
	})
}

func (c *subagentCoordinator) emitSubagentCompleted(parentSessionID string, run store.AgentRun) {
	payload, _ := json.Marshal(map[string]any{
		"run": ToAgentRunDTO(run),
	})
	c.mgr.hub.Publish(parentSessionID, Event{
		Type:      "subagent.completed",
		Payload:   payload,
		Timestamp: c.mgr.nowFn().UTC(),
	})
}

func (c *subagentCoordinator) lastChildMessageSeq(ctx context.Context, childSessionID string) int {
	msgs, _, err := c.mgr.store.ListMessages(ctx, childSessionID)
	if err != nil || len(msgs) == 0 {
		return 0
	}
	return msgs[len(msgs)-1].Seq
}

func applyVerifierPassedCheck(run store.AgentRun, raw string) store.AgentRun {
	passed, err := parseVerifierPassed(raw)
	if err != nil {
		msg := "verifier verdict invalid (fail-closed): " + err.Error()
		run.Status = store.AgentRunFailed
		run.FailureClass = store.FailureClassVerification
		run.ErrorText = &msg
		return run
	}
	if !passed {
		msg := "verifier reported passed=false"
		run.Status = store.AgentRunFailed
		run.FailureClass = store.FailureClassVerification
		run.ErrorText = &msg
	}
	return run
}

func resolveChildCapabilities(role store.AgentRole, parentMode config.ApprovalMode) (config.ApprovalMode, []string) {
	switch role {
	case store.AgentRoleCode:
		return config.ModeSandboxAuto, nil
	case store.AgentRoleCoder:
		if parentMode == "" {
			parentMode = config.ModeSandboxAuto
		}
		return parentMode, []string{
			"read_file", "search_files", "edit_file", "run_shell",
			"qwg_vault_query", "qwg_vault_status", "qwg_episodic_recover",
			"web_search", "web_fetch", "download_file",
		}
	default:
		return config.ModeReadOnly, []string{
			"read_file", "search_files",
			"qwg_vault_query", "qwg_vault_status", "qwg_episodic_recover",
			"web_search", "web_fetch",
		}
	}
}
