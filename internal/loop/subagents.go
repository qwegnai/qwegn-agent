package loop

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
)

const (
	defaultSubagentMaxDepth             = 1
	defaultSubagentMaxConcurrent        = 3
	defaultAutomationGraphMaxConcurrent = 2
	maxSubagentSummaryBytes             = 8192
)

// ErrSubagentNotFound reports a subagent run ID that does not exist.
var ErrSubagentNotFound = errors.New("loop: subagent run not found")

type groupKey struct {
	parentSessionID string
	groupID         string
}

type subagentExec struct {
	runID           string
	parentSessionID string
	childSessionID  string
	groupID         string
	nodeKey         string
	cancel          context.CancelFunc
	done            chan struct{}
}

type dagNode struct {
	run          store.AgentRun
	spec         tools.DelegateTaskSpec
	allowedTools []string
	unattended   bool
	autopilot    bool
	grants       []store.SessionAllowRule
	boundSecrets []string
	automationID string
}

type dagStepResult struct {
	nodeKey string
	run     store.AgentRun
}

type subagentCoordinator struct {
	mgr     *Manager
	sem     chan struct{}
	autoSem chan struct{}

	mu           sync.Mutex
	byRunID      map[string]*subagentExec
	byParent     map[string]map[string]*subagentExec
	batchStops   map[groupKey]context.CancelFunc
	activeGroups map[groupKey]struct{}
}

func newSubagentCoordinator(mgr *Manager) *subagentCoordinator {
	return &subagentCoordinator{
		mgr:          mgr,
		sem:          make(chan struct{}, defaultSubagentMaxConcurrent),
		autoSem:      make(chan struct{}, defaultAutomationGraphMaxConcurrent),
		byRunID:      make(map[string]*subagentExec),
		byParent:     make(map[string]map[string]*subagentExec),
		batchStops:   make(map[groupKey]context.CancelFunc),
		activeGroups: make(map[groupKey]struct{}),
	}
}

func (c *subagentCoordinator) nodeSem(unattended bool) chan struct{} {
	if unattended {
		return c.autoSem
	}
	return c.sem
}

func (c *subagentCoordinator) tryLockGroup(parentSessionID, groupID string) bool {
	gk := groupKey{parentSessionID: parentSessionID, groupID: groupID}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, busy := c.activeGroups[gk]; busy {
		return false
	}
	c.activeGroups[gk] = struct{}{}
	return true
}

func (c *subagentCoordinator) unlockGroup(parentSessionID, groupID string) {
	c.mu.Lock()
	delete(c.activeGroups, groupKey{parentSessionID: parentSessionID, groupID: groupID})
	c.mu.Unlock()
}

func (c *subagentCoordinator) isGroupActive(parentSessionID, groupID string) bool {
	if groupID == "" {
		return false
	}
	c.mu.Lock()
	_, busy := c.activeGroups[groupKey{parentSessionID: parentSessionID, groupID: groupID}]
	c.mu.Unlock()
	return busy
}

func (c *subagentCoordinator) handleDelegateTask(
	ctx context.Context,
	parentRun *activeRun,
	parentSess store.Session,
	req tools.DelegateTaskRequest,
) (tools.DelegateTaskResult, error) {
	switch req.Action {
	case "list":
		return c.handleList(ctx, parentSess.ID, req.GroupID)
	case "stop":
		return c.handleStop(ctx, parentSess.ID, req.SubagentID, req.GroupID)
	case "continue":
		return c.handleContinue(ctx, parentRun, parentSess, req)
	case "steer":
		return c.handleSteer(parentSess.ID, req.SubagentID, req.Message)
	case "retry_branch":
		return c.handleRetryBranch(ctx, parentRun, parentSess, req)
	case "merge":
		return c.handleMerge(ctx, parentSess.ID, req.SubagentID, req.Force)
	case "discard":
		return c.handleDiscard(ctx, parentSess.ID, req.SubagentID)
	case "spawn":
		return c.handleSpawn(ctx, parentRun, parentSess, req)
	default:
		return tools.DelegateTaskResult{}, fmt.Errorf("delegate_task: unsupported action %q", req.Action)
	}
}

func (c *subagentCoordinator) handleList(ctx context.Context, parentSessionID, groupID string) (tools.DelegateTaskResult, error) {
	runs, err := c.mgr.store.ListAgentRuns(ctx, parentSessionID)
	if err != nil {
		return tools.DelegateTaskResult{}, err
	}
	edges, err := c.mgr.store.ListAgentEdges(ctx, parentSessionID)
	if err != nil {
		return tools.DelegateTaskResult{}, err
	}
	runByID := make(map[string]store.AgentRun, len(runs))
	var summaries []tools.DelegateRunSummary
	for _, r := range runs {
		runByID[r.ID] = r
		if groupID != "" && r.GroupID != groupID {
			continue
		}
		summaries = append(summaries, toDelegateRunSummary(r))
	}
	edgeSummaries := make([]tools.DelegateEdgeSummary, 0, len(edges))
	for _, e := range edges {
		fromRun, okFrom := runByID[e.FromRunID]
		toRun, okTo := runByID[e.ToRunID]
		if groupID != "" && ((!okFrom || fromRun.GroupID != groupID) || (!okTo || toRun.GroupID != groupID)) {
			continue
		}
		edgeSummaries = append(edgeSummaries, tools.DelegateEdgeSummary{
			FromRunID: e.FromRunID,
			ToRunID:   e.ToRunID,
			FromKey:   fromRun.NodeKey,
			ToKey:     toRun.NodeKey,
			EdgeKind:  e.EdgeKind,
		})
	}
	return tools.DelegateTaskResult{
		Action:  "list",
		GroupID: groupID,
		Runs:    nonNilRunSummaries(summaries),
		Edges:   edgeSummaries,
	}, nil
}

func (c *subagentCoordinator) handleStop(ctx context.Context, parentSessionID, subagentID, groupID string) (tools.DelegateTaskResult, error) {
	targets, batchCancel := c.matchingStopTargets(parentSessionID, subagentID, groupID)
	if batchCancel != nil {
		batchCancel()
	}
	for _, ex := range targets {
		ex.cancel()
	}
	for _, ex := range targets {
		select {
		case <-ex.done:
		case <-ctx.Done():
			return tools.DelegateTaskResult{}, ctx.Err()
		}
	}
	if subagentID != "" {
		return c.loadSingleRunResult(ctx, parentSessionID, subagentID)
	}
	return c.handleList(ctx, parentSessionID, groupID)
}

func (c *subagentCoordinator) matchingStopTargets(parentSessionID, subagentID, groupID string) ([]*subagentExec, context.CancelFunc) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var targets []*subagentExec
	for id, exec := range c.byParent[parentSessionID] {
		if id == subagentID || (subagentID == "" && groupID != "" && exec.groupID == groupID) {
			targets = append(targets, exec)
		}
	}
	var batchCancel context.CancelFunc
	if subagentID == "" && groupID != "" {
		batchCancel = c.batchStops[groupKey{parentSessionID: parentSessionID, groupID: groupID}]
	}
	return targets, batchCancel
}

func (c *subagentCoordinator) loadSingleRunResult(ctx context.Context, parentSessionID, subagentID string) (tools.DelegateTaskResult, error) {
	run, err := c.mgr.store.GetAgentRun(ctx, subagentID)
	if err != nil {
		return tools.DelegateTaskResult{}, err
	}
	if run.ParentSessionID != parentSessionID {
		return tools.DelegateTaskResult{}, ErrSubagentNotFound
	}
	return tools.DelegateTaskResult{Action: "stop", GroupID: run.GroupID, Runs: []tools.DelegateRunSummary{toDelegateRunSummary(run)}}, nil
}

func (c *subagentCoordinator) handleSpawn(
	ctx context.Context,
	parentRun *activeRun,
	parentSess store.Session,
	req tools.DelegateTaskRequest,
) (tools.DelegateTaskResult, error) {
	depth := 1
	if parentRun != nil {
		depth = parentRun.subagentDepth + 1
	}
	if depth > defaultSubagentMaxDepth {
		return tools.DelegateTaskResult{}, fmt.Errorf("delegate_task: max subagent depth (%d) reached", defaultSubagentMaxDepth)
	}
	if err := checkReadOnlySpawnSpecs(parentSess.ApprovalMode, req.Tasks); err != nil {
		return tools.DelegateTaskResult{}, err
	}

	groupID := req.GroupID
	if groupID == "" {
		groupID = "grp_" + store.NewID()
	}
	if !c.tryLockGroup(parentSess.ID, groupID) {
		return tools.DelegateTaskResult{}, ErrSessionBusy
	}

	nodes, edges, err := c.createBatchRecords(ctx, parentRun, parentSess, groupID, depth, req.Tasks)
	if err != nil {
		c.unlockGroup(parentSess.ID, groupID)
		return tools.DelegateTaskResult{}, err
	}
	c.emitSubagentStarted(parentSess.ID, groupID, nodes, edges)

	if req.Wait {
		defer c.unlockGroup(parentSess.ID, groupID)
		results := c.runBatchDAG(ctx, parentRun, parentSess, nodes, edges)
		return tools.DelegateTaskResult{
			Action:  "spawn",
			GroupID: groupID,
			Runs:    results,
			Edges:   toDelegateEdgeSummaries(nodes, edges),
		}, nil
	}

	initialRuns := summarizeNodes(nodes)
	initialEdges := toDelegateEdgeSummaries(nodes, edges)
	bgCtx, bgCancel := context.WithCancel(context.Background())
	c.registerBatchCancel(parentSess.ID, groupID, bgCancel)
	c.mgr.wg.Go(func() {
		defer c.unlockGroup(parentSess.ID, groupID)
		defer c.unregisterBatchCancel(parentSess.ID, groupID)
		defer bgCancel()
		c.runBatchDAG(bgCtx, parentRun, parentSess, nodes, edges)
	})

	return tools.DelegateTaskResult{
		Action:  "spawn",
		GroupID: groupID,
		Runs:    initialRuns,
		Edges:   initialEdges,
	}, nil
}

func checkReadOnlySpawnSpecs(mode config.ApprovalMode, specs []tools.DelegateTaskSpec) error {
	if mode != config.ModeReadOnly {
		return nil
	}
	for _, spec := range specs {
		if spec.Role == store.AgentRoleCoder {
			return errors.New("delegate_task: coder subagents cannot run inside a read-only parent session")
		}
		if spec.Role == store.AgentRoleCode && !spec.IsReadOnlyCode() {
			return errors.New("delegate_task: mutating code nodes (read_only=false) cannot run inside a read-only parent session")
		}
	}
	return nil
}

func (c *subagentCoordinator) executeNodeWithSemaphore(
	ctx context.Context,
	parentSess store.Session,
	node *dagNode,
	prompt string,
	budget *groupTokenBudget,
	hasOnFail bool,
	deferEmptyCleanup bool,
) store.AgentRun {
	sem := c.nodeSem(node.unattended)
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-ctx.Done():
		return c.markCancelledRun(parentSess.ID, node.run)
	}
	return c.executeChildTurn(ctx, parentSess.ID, node.run, childTurnOpts{
		prompt:            prompt,
		maxSteps:          node.spec.MaxSteps,
		allowedTools:      node.allowedTools,
		forkedPrefix:      node.spec.Fork,
		outputSchema:      node.spec.OutputSchema,
		unattended:        node.unattended,
		autopilot:         node.autopilot,
		grants:            slices.Clone(node.grants),
		boundSecrets:      slices.Clone(node.boundSecrets),
		automationID:      node.automationID,
		groupBudget:       budget,
		checkVerifierPass: node.spec.Role == store.AgentRoleVerifier && hasOnFail,
		deferEmptyCleanup: deferEmptyCleanup,
	})
}

func (c *subagentCoordinator) markCancelledRun(parentSessionID string, run store.AgentRun) store.AgentRun {
	now := c.mgr.nowFn().UTC()
	msg := "cancelled"
	run.Status = store.AgentRunCancelled
	run.FailureClass = store.FailureClassNone
	run.ErrorText = &msg
	run.FinishedAt = &now
	_ = c.mgr.store.UpdateAgentRun(context.Background(), run)
	c.emitSubagentCompleted(parentSessionID, run)
	return run
}

func (c *subagentCoordinator) loadAndValidateContinueTarget(
	ctx context.Context,
	parentSess store.Session,
	subagentID string,
) (store.AgentRun, error) {
	run, err := c.mgr.store.GetAgentRun(ctx, subagentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.AgentRun{}, ErrSubagentNotFound
		}
		return store.AgentRun{}, err
	}
	if run.ParentSessionID != parentSess.ID {
		return store.AgentRun{}, ErrSubagentNotFound
	}
	if run.ChildSessionID == "" {
		return store.AgentRun{}, fmt.Errorf("delegate_task: role=%q node %q has no LLM session; use action='retry_branch' instead", run.Role, run.NodeKey)
	}
	if run.Status == store.AgentRunQueued || run.Status == store.AgentRunRunning {
		return store.AgentRun{}, ErrSessionBusy
	}
	if run.Role == store.AgentRoleCoder && parentSess.ApprovalMode == config.ModeReadOnly {
		return store.AgentRun{}, errors.New("delegate_task: coder subagents cannot continue in read-only mode")
	}
	return run, nil
}

func (c *subagentCoordinator) handleContinue(
	ctx context.Context,
	parentRun *activeRun,
	parentSess store.Session,
	req tools.DelegateTaskRequest,
) (tools.DelegateTaskResult, error) {
	run, err := c.loadAndValidateContinueTarget(ctx, parentSess, req.SubagentID)
	if err != nil {
		return tools.DelegateTaskResult{}, err
	}

	_, allowed := resolveChildCapabilities(run.Role, parentSess.ApprovalMode)
	forkedPrefix := false
	if childSess, cErr := c.mgr.store.GetSession(ctx, run.ChildSessionID); cErr == nil && childSess.ForkFromSeq != nil && *childSess.ForkFromSeq > 0 {
		forkedPrefix = true
	}
	updated := c.executeChildTurn(ctx, parentSess.ID, run, childTurnOpts{
		prompt:       req.Message,
		maxSteps:     toolsMaxStepsForContinue(req.Tasks),
		allowedTools: allowed,
		forkedPrefix: forkedPrefix,
		unattended:   parentRun != nil && parentRun.unattended,
		autopilot:    parentRun != nil && parentRun.autopilot,
		grants:       slices.Clone(grantsOf(parentRun)),
		boundSecrets: slices.Clone(boundSecretsOf(parentRun)),
		automationID: automationIDOf(parentRun),
		groupBudget:  newGroupTokenBudget(parentRun),
	})
	return tools.DelegateTaskResult{
		Action:  "continue",
		GroupID: updated.GroupID,
		Runs:    []tools.DelegateRunSummary{toDelegateRunSummary(updated)},
	}, nil
}

func toolsMaxStepsForContinue(tasks []tools.DelegateTaskSpec) int {
	if len(tasks) > 0 && tasks[0].MaxSteps > 0 {
		return tasks[0].MaxSteps
	}
	return 0
}

func (c *subagentCoordinator) executeChildTurn(
	parentCtx context.Context,
	parentSessionID string,
	agentRun store.AgentRun,
	opts childTurnOpts,
) store.AgentRun {
	if agentRun.ChildSessionID == "" {
		return c.finalizeFailedChild(parentSessionID, agentRun, "non-LLM node cannot execute an LLM child turn")
	}
	childCtx, childCancel := context.WithCancel(parentCtx)
	execRec := c.registerActiveExec(agentRun, childCancel)
	defer c.unregisterActiveExec(execRec)

	now := c.mgr.nowFn().UTC()
	agentRun.StartedAt = &now
	agentRun.Status = store.AgentRunRunning
	agentRun.FailureClass = store.FailureClassNone
	agentRun.ErrorText = nil
	_ = c.mgr.store.UpdateAgentRun(context.Background(), agentRun)
	c.mgr.emitSubagentProgress(parentSessionID, agentRun.ID, 1, opts.maxSteps)

	beforeSeq := c.lastChildMessageSeq(childCtx, agentRun.ChildSessionID)
	if _, _, err := c.mgr.persistUserTurn(childCtx, agentRun.ChildSessionID, TurnRequest{Content: opts.prompt}); err != nil {
		return c.finalizeFailedChild(parentSessionID, agentRun, err.Error())
	}

	turnCtx, turnCancel := context.WithCancel(childCtx)
	run := c.newChildActiveRun(childCtx, parentSessionID, agentRun, opts, turnCancel, now)
	defer run.redactor.Clear()
	c.mgr.mu.Lock()
	c.mgr.activeRuns[agentRun.ChildSessionID] = run
	c.mgr.mu.Unlock()

	c.mgr.executeTurn(turnCtx, run, opts.prompt, opts.maxSteps)

	if childCtx.Err() == nil {
		c.maybeSynthesizeChildSummary(childCtx, run, agentRun, beforeSeq)
	}

	updated, lastText := c.collectChildOutcomeWithText(childCtx, agentRun, beforeSeq, run.finishCode, run.finishText)
	normJSON := lastText
	if updated.Status == store.AgentRunSucceeded && len(opts.outputSchema) > 0 {
		updated, normJSON = c.enforceOutputSchema(childCtx, parentSessionID, updated, lastText, opts)
	}
	if updated.Status == store.AgentRunSucceeded && opts.checkVerifierPass {
		updated = applyVerifierPassedCheck(updated, normJSON)
	}
	if updated.WorktreePath != "" {
		updated = c.finalizeWorktreeRun(updated, childCtx.Err() == nil && len(opts.outputSchema) == 0, opts.deferEmptyCleanup)
	}
	_ = c.mgr.store.UpdateAgentRun(context.Background(), updated)
	c.emitSubagentCompleted(parentSessionID, updated)
	return updated
}

func (c *subagentCoordinator) finalizeFailedChild(parentSessionID string, run store.AgentRun, errMsg string) store.AgentRun {
	now := c.mgr.nowFn().UTC()
	run.Status = store.AgentRunFailed
	run.ErrorText = &errMsg
	run.FinishedAt = &now
	_ = c.mgr.store.UpdateAgentRun(context.Background(), run)
	c.emitSubagentCompleted(parentSessionID, run)
	return run
}

func (c *subagentCoordinator) collectChildOutcomeWithText(childCtx context.Context, run store.AgentRun, beforeSeq int, finishCode, finishText string) (store.AgentRun, string) {
	bgCtx := context.Background()
	now := c.mgr.nowFn().UTC()
	run.FinishedAt = &now

	sess, sErr := c.mgr.store.GetSession(bgCtx, run.ChildSessionID)
	if sErr == nil {
		run.TokensInput = sess.TokensInput
		run.TokensOutput = sess.TokensOutput
	}
	msgs, partsByMsg, mErr := c.mgr.store.ListMessages(bgCtx, run.ChildSessionID)
	lastText, assistantCount := summarizeChildAssistantMessages(msgs, partsByMsg, mErr, beforeSeq)
	run.StepsUsed = assistantCount

	if lastText != "" {
		if len(lastText) > maxSubagentSummaryBytes && c.mgr.store != nil {
			if b, bErr := c.mgr.store.PutBlob(bgCtx, store.BlobPurposeToolOutput, "text/plain; charset=utf-8", "subagent_output.txt", []byte(lastText)); bErr == nil {
				run.OutputBlobID = &b.SHA256
			}
		}
		summary := truncateUTF8Bytes(lastText, maxSubagentSummaryBytes)
		run.OutputSummary = &summary
	}

	applyChildFinalStatus(&run, childCtx.Err() != nil, sErr == nil, sess.Status, lastText, finishCode, finishText)
	return run, lastText
}

func summarizeChildAssistantMessages(msgs []store.Message, partsByMsg map[string][]store.MessagePart, err error, beforeSeq int) (lastText string, assistantCount int) {
	if err != nil {
		return "", 0
	}
	for _, m := range msgs {
		if m.Role != store.RoleAssistant || m.Seq <= beforeSeq {
			continue
		}
		assistantCount++
		if txt := strings.TrimSpace(joinTextParts(partsByMsg[m.ID])); txt != "" {
			lastText = txt
		}
	}
	return lastText, assistantCount
}

func applyChildFinalStatus(run *store.AgentRun, cancelled, hasSess bool, sessStatus store.SessionStatus, lastText, finishCode, finishText string) {
	switch {
	case cancelled:
		msg := "cancelled"
		run.Status = store.AgentRunCancelled
		run.FailureClass = store.FailureClassNone
		run.ErrorText = &msg
	case finishCode == "TOKEN_BUDGET_EXCEEDED":
		msg := finishText
		if msg == "" {
			msg = "token budget exceeded"
		}
		run.Status = store.AgentRunFailed
		run.FailureClass = store.FailureClassBudgetExhausted
		run.ErrorText = &msg
	case hasSess && sessStatus == store.SessionError:
		msg := "child turn ended with engine or store error"
		run.Status = store.AgentRunFailed
		run.ErrorText = &msg
	case hasSess && sessStatus == store.SessionPaused && lastText == "":
		msg := "subagent paused without producing a summary"
		run.Status = store.AgentRunFailed
		run.ErrorText = &msg
	default:
		run.Status = store.AgentRunSucceeded
		run.FailureClass = store.FailureClassNone
	}
}

func (c *subagentCoordinator) maybeSynthesizeChildSummary(ctx context.Context, run *activeRun, agentRun store.AgentRun, beforeSeq int) {
	sess, pausedMaxSteps, ok := c.childNeedsSynthesis(ctx, agentRun.ChildSessionID, beforeSeq)
	if !ok {
		return
	}
	settings := c.mgr.settings.Get()
	chatMsgs, _, bErr := c.mgr.buildChatMessages(ctx, sess, settings)
	if bErr != nil {
		return
	}
	chatMsgs = append(chatMsgs, engine.ChatMessage{
		Role:    "user",
		Content: subagentSynthesisPrompt(agentRun.Role),
	})
	out, ok := c.streamSynthesisAssistant(ctx, sess, settings, chatMsgs)
	if !ok {
		return
	}
	if _, pErr := c.mgr.persistAssistantMessage(ctx, run, agentRun.ChildSessionID, out); pErr == nil && pausedMaxSteps {
		_ = c.mgr.store.UpdateSessionStatus(ctx, sess.ID, store.SessionIdle, store.PauseReasonNone, nil)
	}
}

func (c *subagentCoordinator) childNeedsSynthesis(ctx context.Context, childSessionID string, beforeSeq int) (sess store.Session, pausedMaxSteps, needed bool) {
	sess, err := c.mgr.store.GetSession(ctx, childSessionID)
	if err != nil {
		return store.Session{}, false, false
	}
	msgs, partsByMsg, mErr := c.mgr.store.ListMessages(ctx, childSessionID)
	if mErr != nil {
		return store.Session{}, false, false
	}
	lastText, assistantCount := summarizeChildAssistantMessages(msgs, partsByMsg, nil, beforeSeq)
	pausedMaxSteps = sess.Status == store.SessionPaused && sess.PauseReason == store.PauseReasonMaxSteps
	if !pausedMaxSteps && (assistantCount < 1 || lastText != "") {
		return store.Session{}, false, false
	}
	return sess, pausedMaxSteps, true
}

func (c *subagentCoordinator) streamSynthesisAssistant(
	ctx context.Context,
	sess store.Session,
	settings config.Settings,
	chatMsgs []engine.ChatMessage,
) (assembledAssistant, bool) {
	sampling, effort, _ := c.mgr.resolveEffectiveStepSampling(nil, sess, settings, "")
	budget := c.mgr.probeContextBudget(ctx)
	maxTok := resolveStepMaxTokens(sess.ParamsJSON, budget)
	req := engine.ChatRequest{
		Model:             stringValue(sess.ModelID),
		Messages:          chatMsgs,
		Tools:             nil,
		Stream:            true,
		Temperature:       sampling.Temperature,
		TopP:              sampling.TopP,
		TopK:              sampling.TopK,
		RepetitionPenalty: sampling.RepetitionPenalty,
		MaxTokens:         &maxTok,
		ReasoningEffort:   effort,
		CachePrompt:       true,
		CacheSalt:         sess.CacheSalt,
		SessionID:         sess.QwgSessionID,
		RequestID:         "req_" + store.NewID(),
	}
	var textBuf, reasBuf strings.Builder
	var out assembledAssistant
	reasDetector := newStreamLoopDetector(true)
	textDetector := newStreamLoopDetector(false)
	var loopAbort *streamLoopAbortError
	stepCtx, cancelStep := context.WithCancel(ctx)
	defer cancelStep()
	if err := c.mgr.engine.StreamChat(stepCtx, req, func(ch engine.ChatChunk) error {
		if ch.RequestID != "" {
			out.requestID = ch.RequestID
		}
		if ch.ReasoningDelta != "" {
			reasBuf.WriteString(ch.ReasoningDelta)
			if tripped, reason := reasDetector.Write(ch.ReasoningDelta); tripped {
				loopAbort = &streamLoopAbortError{channel: "reasoning", reason: reason, chars: reasBuf.Len()}
				cancelStep()
				return loopAbort
			}
		}
		if ch.TextDelta != "" {
			textBuf.WriteString(ch.TextDelta)
			if tripped, reason := textDetector.Write(ch.TextDelta); tripped {
				loopAbort = &streamLoopAbortError{channel: "content", reason: reason, chars: textBuf.Len()}
				cancelStep()
				return loopAbort
			}
		}
		if ch.Usage != nil {
			u := *ch.Usage
			out.usage = &u
		}
		return nil
	}); err != nil || loopAbort != nil || strings.TrimSpace(textBuf.String()) == "" {
		return assembledAssistant{}, false
	}
	out.reasoning = reasBuf.String()
	out.content = textBuf.String()
	return out, true
}

// StopSubagent cancels one active child subagent by run ID and returns its updated record.
func (m *Manager) StopSubagent(ctx context.Context, runID string) (store.AgentRun, error) {
	run, err := m.store.GetAgentRun(ctx, runID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.AgentRun{}, ErrSubagentNotFound
		}
		return store.AgentRun{}, err
	}
	m.subagents.mu.Lock()
	ex := m.subagents.byRunID[runID]
	m.subagents.mu.Unlock()
	if ex != nil {
		ex.cancel()
		select {
		case <-ex.done:
		case <-ctx.Done():
			return run, ctx.Err()
		}
	} else if run.Status == store.AgentRunQueued || run.Status == store.AgentRunRunning {
		now := m.nowFn().UTC()
		msg := "stopped by user"
		run.Status = store.AgentRunCancelled
		run.FailureClass = store.FailureClassNone
		run.ErrorText = &msg
		run.FinishedAt = &now
		_ = m.store.UpdateAgentRun(ctx, run)
		m.subagents.emitSubagentCompleted(run.ParentSessionID, run)
		return run, nil
	}
	return m.store.GetAgentRun(ctx, runID)
}

func (c *subagentCoordinator) CancelParent(parentSessionID string) {
	c.mu.Lock()
	execs := make([]*subagentExec, 0, len(c.byParent[parentSessionID]))
	for _, ex := range c.byParent[parentSessionID] {
		execs = append(execs, ex)
	}
	var cancels []context.CancelFunc
	for k, fn := range c.batchStops {
		if k.parentSessionID == parentSessionID {
			cancels = append(cancels, fn)
		}
	}
	c.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	for _, ex := range execs {
		ex.cancel()
	}
}

func (c *subagentCoordinator) CancelAll() {
	c.mu.Lock()
	var execs []*subagentExec
	for _, ex := range c.byRunID {
		execs = append(execs, ex)
	}
	cancels := make([]context.CancelFunc, 0, len(c.batchStops))
	for _, fn := range c.batchStops {
		cancels = append(cancels, fn)
	}
	c.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	for _, ex := range execs {
		ex.cancel()
	}
}

func (c *subagentCoordinator) registerActiveExec(run store.AgentRun, cancel context.CancelFunc) *subagentExec {
	ex := &subagentExec{
		runID:           run.ID,
		parentSessionID: run.ParentSessionID,
		childSessionID:  run.ChildSessionID,
		groupID:         run.GroupID,
		nodeKey:         run.NodeKey,
		cancel:          cancel,
		done:            make(chan struct{}),
	}
	c.mu.Lock()
	c.byRunID[run.ID] = ex
	if c.byParent[run.ParentSessionID] == nil {
		c.byParent[run.ParentSessionID] = make(map[string]*subagentExec)
	}
	c.byParent[run.ParentSessionID][run.ID] = ex
	c.mu.Unlock()
	return ex
}

func (c *subagentCoordinator) unregisterActiveExec(ex *subagentExec) {
	ex.cancel()
	c.mu.Lock()
	delete(c.byRunID, ex.runID)
	if m, ok := c.byParent[ex.parentSessionID]; ok {
		delete(m, ex.runID)
		if len(m) == 0 {
			delete(c.byParent, ex.parentSessionID)
		}
	}
	c.mu.Unlock()
	close(ex.done)
}

func (c *subagentCoordinator) registerBatchCancel(parentSessionID, groupID string, cancel context.CancelFunc) {
	c.mu.Lock()
	c.batchStops[groupKey{parentSessionID: parentSessionID, groupID: groupID}] = cancel
	c.mu.Unlock()
}

func (c *subagentCoordinator) unregisterBatchCancel(parentSessionID, groupID string) {
	c.mu.Lock()
	delete(c.batchStops, groupKey{parentSessionID: parentSessionID, groupID: groupID})
	c.mu.Unlock()
}
