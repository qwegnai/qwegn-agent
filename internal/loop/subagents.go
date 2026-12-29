package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
	"github.com/qwegnai/qwegn-agent/internal/vault"
)

const (
	defaultSubagentMaxDepth      = 1
	defaultSubagentMaxConcurrent = 3
	maxSubagentSummaryBytes      = 8192
)

// ErrSubagentNotFound reports a subagent run ID that does not exist.
var ErrSubagentNotFound = errors.New("loop: subagent run not found")

type subagentExec struct {
	runID           string
	parentSessionID string
	childSessionID  string
	groupID         string
	nodeKey         string
	cancel          context.CancelFunc
	done            chan struct{}
}

type subagentCoordinator struct {
	mgr *Manager
	sem chan struct{}

	mu         sync.Mutex
	byRunID    map[string]*subagentExec
	byParent   map[string]map[string]*subagentExec
	batchStops map[string][]context.CancelFunc
}

func newSubagentCoordinator(mgr *Manager) *subagentCoordinator {
	return &subagentCoordinator{
		mgr:        mgr,
		sem:        make(chan struct{}, defaultSubagentMaxConcurrent),
		byRunID:    make(map[string]*subagentExec),
		byParent:   make(map[string]map[string]*subagentExec),
		batchStops: make(map[string][]context.CancelFunc),
	}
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
	targets := c.matchingActiveExecs(parentSessionID, subagentID, groupID)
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

func (c *subagentCoordinator) matchingActiveExecs(parentSessionID, subagentID, groupID string) []*subagentExec {
	c.mu.Lock()
	defer c.mu.Unlock()
	var targets []*subagentExec
	for id, exec := range c.byParent[parentSessionID] {
		if id == subagentID || (subagentID == "" && groupID != "" && exec.groupID == groupID) {
			targets = append(targets, exec)
		}
	}
	return targets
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
	for _, spec := range req.Tasks {
		if spec.Role == store.AgentRoleCoder && parentSess.ApprovalMode == config.ModeReadOnly {
			return tools.DelegateTaskResult{}, errors.New("delegate_task: coder subagents cannot run inside a read-only parent session")
		}
	}

	groupID := req.GroupID
	if groupID == "" {
		groupID = "grp_" + store.NewID()
	}

	nodes, edges, err := c.createBatchRecords(ctx, parentRun, parentSess, groupID, depth, req.Tasks)
	if err != nil {
		return tools.DelegateTaskResult{}, err
	}
	c.emitSubagentStarted(parentSess.ID, groupID, nodes, edges)

	if req.Wait {
		results := c.runBatchDAG(ctx, parentSess, nodes, edges)
		return tools.DelegateTaskResult{
			Action:  "spawn",
			GroupID: groupID,
			Runs:    results,
			Edges:   toDelegateEdgeSummaries(nodes, edges),
		}, nil
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	c.registerBatchCancel(parentSess.ID, bgCancel)
	c.mgr.wg.Go(func() {
		defer c.unregisterBatchCancel(parentSess.ID, bgCancel)
		defer bgCancel()
		c.runBatchDAG(bgCtx, parentSess, nodes, edges)
	})

	summaries := make([]tools.DelegateRunSummary, 0, len(nodes))
	for _, n := range nodes {
		summaries = append(summaries, toDelegateRunSummary(n.run))
	}
	return tools.DelegateTaskResult{
		Action:  "spawn",
		GroupID: groupID,
		Runs:    summaries,
		Edges:   toDelegateEdgeSummaries(nodes, edges),
	}, nil
}

type dagNode struct {
	run          store.AgentRun
	spec         tools.DelegateTaskSpec
	allowedTools []string
	unattended   bool
	autopilot    bool
	grants       []store.SessionAllowRule
}

func (c *subagentCoordinator) createBatchRecords(
	ctx context.Context,
	parentRun *activeRun,
	parentSess store.Session,
	groupID string,
	depth int,
	specs []tools.DelegateTaskSpec,
) ([]*dagNode, []store.AgentEdge, error) {
	var parentRunIDPtr *string
	if parentRun != nil && parentRun.subagentRunID != "" {
		id := parentRun.subagentRunID
		parentRunIDPtr = &id
	}

	nodes := make([]*dagNode, 0, len(specs))
	byKey := make(map[string]*dagNode, len(specs))
	var createdWorktrees []string
	cleanupWorktrees := func() {
		for _, wt := range createdWorktrees {
			_ = sandbox.RemoveIsolatedWorkspace(wt)
		}
	}
	for _, spec := range specs {
		childMode, allowed := resolveChildCapabilities(spec.Role, parentSess.ApprovalMode)
		runID := store.NewID()
		childSess, worktreeDir, err := c.prepareChildWorkspaceAndSession(ctx, parentSess, spec, runID, childMode)
		if err != nil {
			cleanupWorktrees()
			return nil, nil, err
		}
		if worktreeDir != "" {
			createdWorktrees = append(createdWorktrees, worktreeDir)
		}
		agentRun, err := c.mgr.store.CreateAgentRun(ctx, store.AgentRun{
			ID:              runID,
			ParentSessionID: parentSess.ID,
			ChildSessionID:  childSess.ID,
			ParentRunID:     parentRunIDPtr,
			GroupID:         groupID,
			NodeKey:         spec.NodeKey,
			Role:            spec.Role,
			Goal:            spec.Goal,
			Depth:           depth,
			Status:          store.AgentRunQueued,
			WorkspaceMode:   spec.WorkspaceMode,
			WorktreePath:    worktreeDir,
		})
		if err != nil {
			cleanupWorktrees()
			return nil, nil, err
		}
		n := &dagNode{
			run:          agentRun,
			spec:         spec,
			allowedTools: allowed,
			unattended:   parentRun != nil && parentRun.unattended,
			autopilot:    parentRun != nil && parentRun.autopilot,
			grants:       slices.Clone(grantsOf(parentRun)),
		}
		nodes = append(nodes, n)
		byKey[spec.NodeKey] = n
	}

	edges := make([]store.AgentEdge, 0)
	for _, n := range nodes {
		for _, depKey := range n.spec.DependsOn {
			upstream := byKey[depKey]
			edge, err := c.mgr.store.CreateAgentEdge(ctx, store.AgentEdge{
				ParentSessionID: parentSess.ID,
				FromRunID:       upstream.run.ID,
				ToRunID:         n.run.ID,
				EdgeKind:        "depends_on",
			})
			if err != nil {
				cleanupWorktrees()
				return nil, nil, err
			}
			edges = append(edges, edge)
		}
	}
	return nodes, edges, nil
}

type dagStepResult struct {
	nodeKey string
	run     store.AgentRun
}

func (c *subagentCoordinator) runBatchDAG(
	ctx context.Context,
	parentSess store.Session,
	nodes []*dagNode,
	edges []store.AgentEdge,
) []tools.DelegateRunSummary {
	byKey, remDeps, revAdj := buildDAGState(nodes, edges)
	ready := collectZeroDegreeNodes(nodes, remDeps)
	doneCh := make(chan dagStepResult, len(nodes))
	started := make(map[string]bool, len(nodes))
	settled := 0

	for settled < len(nodes) {
		ready = c.launchReadyNodes(ctx, parentSess, ready, byKey, started, doneCh)
		res := <-doneCh
		settled++
		byKey[res.nodeKey].run = res.run

		if res.run.Status == store.AgentRunSucceeded {
			for _, depKey := range revAdj[res.nodeKey] {
				remDeps[depKey]--
				if remDeps[depKey] == 0 {
					ready = append(ready, depKey)
				}
			}
			continue
		}
		settled += c.blockDownstreamNodes(parentSess.ID, res.nodeKey, revAdj, byKey, started)
	}

	out := make([]tools.DelegateRunSummary, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, toDelegateRunSummary(n.run))
	}
	return out
}

func buildDAGState(nodes []*dagNode, edges []store.AgentEdge) (
	byKey map[string]*dagNode,
	remDeps map[string]int,
	revAdj map[string][]string,
) {
	byKey = make(map[string]*dagNode, len(nodes))
	byID := make(map[string]*dagNode, len(nodes))
	remDeps = make(map[string]int, len(nodes))
	revAdj = make(map[string][]string, len(nodes))
	for _, n := range nodes {
		byKey[n.spec.NodeKey] = n
		byID[n.run.ID] = n
	}
	for _, e := range edges {
		fromNode := byID[e.FromRunID]
		toNode := byID[e.ToRunID]
		if fromNode != nil && toNode != nil {
			remDeps[toNode.spec.NodeKey]++
			revAdj[fromNode.spec.NodeKey] = append(revAdj[fromNode.spec.NodeKey], toNode.spec.NodeKey)
		}
	}
	return byKey, remDeps, revAdj
}

func collectZeroDegreeNodes(nodes []*dagNode, remDeps map[string]int) []string {
	var ready []string
	for _, n := range nodes {
		if remDeps[n.spec.NodeKey] == 0 {
			ready = append(ready, n.spec.NodeKey)
		}
	}
	return ready
}

func (c *subagentCoordinator) launchReadyNodes(
	ctx context.Context,
	parentSess store.Session,
	ready []string,
	byKey map[string]*dagNode,
	started map[string]bool,
	doneCh chan<- dagStepResult,
) []string {
	for _, key := range ready {
		if started[key] {
			continue
		}
		started[key] = true
		node := byKey[key]
		prompt := composeSubagentPrompt(node, byKey)
		c.mgr.wg.Go(func() {
			finalRun := c.executeNodeWithSemaphore(ctx, parentSess, node, prompt)
			doneCh <- dagStepResult{nodeKey: key, run: finalRun}
		})
	}
	return nil
}

func (c *subagentCoordinator) blockDownstreamNodes(
	parentSessionID, failedKey string,
	revAdj map[string][]string,
	byKey map[string]*dagNode,
	started map[string]bool,
) int {
	blockedCount := 0
	queue := append([]string(nil), revAdj[failedKey]...)
	for len(queue) > 0 {
		curKey := queue[0]
		queue = queue[1:]
		if started[curKey] {
			continue
		}
		started[curKey] = true
		node := byKey[curKey]
		now := c.mgr.nowFn().UTC()
		msg := fmt.Sprintf("blocked by failed upstream task %q", failedKey)
		node.run.Status = store.AgentRunBlocked
		node.run.ErrorText = &msg
		node.run.FinishedAt = &now
		_ = c.mgr.store.UpdateAgentRun(context.Background(), node.run)
		c.emitSubagentCompleted(parentSessionID, node.run)
		blockedCount++
		queue = append(queue, revAdj[curKey]...)
	}
	return blockedCount
}

func (c *subagentCoordinator) executeNodeWithSemaphore(
	ctx context.Context,
	parentSess store.Session,
	node *dagNode,
	prompt string,
) store.AgentRun {
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-ctx.Done():
		return c.markCancelledRun(parentSess.ID, node.run)
	}
	return c.executeChildTurn(ctx, parentSess.ID, node.run, childTurnOpts{
		prompt:       prompt,
		maxSteps:     node.spec.MaxSteps,
		allowedTools: node.allowedTools,
		forkedPrefix: node.spec.Fork,
		outputSchema: node.spec.OutputSchema,
		unattended:   node.unattended,
		autopilot:    node.autopilot,
		grants:       slices.Clone(node.grants),
	})
}

func (c *subagentCoordinator) markCancelledRun(parentSessionID string, run store.AgentRun) store.AgentRun {
	now := c.mgr.nowFn().UTC()
	msg := "cancelled before start"
	run.Status = store.AgentRunCancelled
	run.ErrorText = &msg
	run.FinishedAt = &now
	_ = c.mgr.store.UpdateAgentRun(context.Background(), run)
	c.emitSubagentCompleted(parentSessionID, run)
	return run
}

func (c *subagentCoordinator) handleContinue(
	ctx context.Context,
	parentRun *activeRun,
	parentSess store.Session,
	req tools.DelegateTaskRequest,
) (tools.DelegateTaskResult, error) {
	run, err := c.mgr.store.GetAgentRun(ctx, req.SubagentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return tools.DelegateTaskResult{}, ErrSubagentNotFound
		}
		return tools.DelegateTaskResult{}, err
	}
	if run.ParentSessionID != parentSess.ID {
		return tools.DelegateTaskResult{}, ErrSubagentNotFound
	}
	if run.Status == store.AgentRunQueued || run.Status == store.AgentRunRunning {
		return tools.DelegateTaskResult{}, ErrSessionBusy
	}
	if run.Role == store.AgentRoleCoder && parentSess.ApprovalMode == config.ModeReadOnly {
		return tools.DelegateTaskResult{}, errors.New("delegate_task: coder subagents cannot continue in read-only mode")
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
	})
	return tools.DelegateTaskResult{
		Action:  "continue",
		GroupID: updated.GroupID,
		Runs:    []tools.DelegateRunSummary{toDelegateRunSummary(updated)},
	}, nil
}

// toolsMaxStepsForContinue resolves an explicit step cap for a continued child
// turn; 0 means unbounded (run until the goal is complete).
func toolsMaxStepsForContinue(tasks []tools.DelegateTaskSpec) int {
	if len(tasks) > 0 && tasks[0].MaxSteps > 0 {
		return tasks[0].MaxSteps
	}
	return 0
}

// inheritParentTokenCaps sets a child run's token caps to the parent's
// remaining delta budget (cap minus usage already spent by the parent).
func inheritParentTokenCaps(m *Manager, parentSessionID string, child *activeRun) {
	m.mu.Lock()
	parent := m.activeRuns[parentSessionID]
	m.mu.Unlock()
	if parent == nil {
		return
	}
	if parent.tokenCapIn > 0 {
		child.tokenCapIn = max(0, parent.tokenCapIn-parent.tokenUsedIn)
	}
	if parent.tokenCapOut > 0 {
		child.tokenCapOut = max(0, parent.tokenCapOut-parent.tokenUsedOut)
	}
}

func (c *subagentCoordinator) executeChildTurn(
	parentCtx context.Context,
	parentSessionID string,
	agentRun store.AgentRun,
	opts childTurnOpts,
) store.AgentRun {
	childCtx, childCancel := context.WithCancel(parentCtx)
	execRec := c.registerActiveExec(agentRun, childCancel)
	defer c.unregisterActiveExec(execRec)

	now := c.mgr.nowFn().UTC()
	if agentRun.StartedAt == nil {
		agentRun.StartedAt = &now
	}
	agentRun.Status = store.AgentRunRunning
	agentRun.ErrorText = nil
	_ = c.mgr.store.UpdateAgentRun(context.Background(), agentRun)
	c.mgr.emitSubagentProgress(parentSessionID, agentRun.ID, 1, opts.maxSteps)

	if _, _, err := c.mgr.persistUserTurn(childCtx, agentRun.ChildSessionID, TurnRequest{Content: opts.prompt}); err != nil {
		return c.finalizeFailedChild(parentSessionID, agentRun, err.Error())
	}

	turnCtx, turnCancel := context.WithCancel(childCtx)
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
		redactor:        vault.NewSessionRedactor(),
		cancel:          turnCancel,
		done:            make(chan struct{}),
		startedAt:       now,
	}
	// Inherit the parent's remaining token delta budget, if any.
	inheritParentTokenCaps(c.mgr, parentSessionID, run)
	if childSess, err := c.mgr.store.GetSession(childCtx, agentRun.ChildSessionID); err == nil {
		run.tokenBaseIn = childSess.TokensInput
		run.tokenBaseOut = childSess.TokensOutput
	}
	defer run.redactor.Clear()
	c.mgr.mu.Lock()
	c.mgr.activeRuns[agentRun.ChildSessionID] = run
	c.mgr.mu.Unlock()

	c.mgr.executeTurn(turnCtx, run, opts.prompt, opts.maxSteps)

	if childCtx.Err() == nil {
		c.maybeSynthesizeChildSummary(childCtx, run, agentRun)
	}

	updated, lastText := c.collectChildOutcomeWithText(childCtx, agentRun)
	if updated.Status == store.AgentRunSucceeded && len(opts.outputSchema) > 0 {
		updated = c.enforceOutputSchema(childCtx, parentSessionID, updated, lastText, opts)
	}
	if childCtx.Err() == nil && updated.WorktreePath != "" {
		updated = c.finalizeWorktreeRun(updated, len(opts.outputSchema) == 0)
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

func (c *subagentCoordinator) collectChildOutcomeWithText(childCtx context.Context, run store.AgentRun) (store.AgentRun, string) {
	bgCtx := context.Background()
	now := c.mgr.nowFn().UTC()
	run.FinishedAt = &now

	sess, sErr := c.mgr.store.GetSession(bgCtx, run.ChildSessionID)
	if sErr == nil {
		run.TokensInput = sess.TokensInput
		run.TokensOutput = sess.TokensOutput
	}
	msgs, partsByMsg, mErr := c.mgr.store.ListMessages(bgCtx, run.ChildSessionID)
	lastText, assistantCount := summarizeChildAssistantMessages(msgs, partsByMsg, mErr)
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

	applyChildFinalStatus(&run, childCtx.Err() != nil, sErr == nil, sess.Status, lastText)
	return run, lastText
}

func summarizeChildAssistantMessages(msgs []store.Message, partsByMsg map[string][]store.MessagePart, err error) (lastText string, assistantCount int) {
	if err != nil {
		return "", 0
	}
	for _, m := range msgs {
		if m.Role != store.RoleAssistant {
			continue
		}
		assistantCount++
		if txt := strings.TrimSpace(joinTextParts(partsByMsg[m.ID])); txt != "" {
			lastText = txt
		}
	}
	return lastText, assistantCount
}

func applyChildFinalStatus(run *store.AgentRun, cancelled, hasSess bool, sessStatus store.SessionStatus, lastText string) {
	switch {
	case cancelled:
		msg := "cancelled"
		run.Status = store.AgentRunCancelled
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
	}
}

func (c *subagentCoordinator) maybeSynthesizeChildSummary(ctx context.Context, run *activeRun, agentRun store.AgentRun) {
	sess, pausedMaxSteps, ok := c.childNeedsSynthesis(ctx, agentRun.ChildSessionID)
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

func (c *subagentCoordinator) childNeedsSynthesis(ctx context.Context, childSessionID string) (sess store.Session, pausedMaxSteps, needed bool) {
	sess, err := c.mgr.store.GetSession(ctx, childSessionID)
	if err != nil {
		return store.Session{}, false, false
	}
	msgs, partsByMsg, mErr := c.mgr.store.ListMessages(ctx, childSessionID)
	if mErr != nil {
		return store.Session{}, false, false
	}
	lastText, assistantCount := summarizeChildAssistantMessages(msgs, partsByMsg, nil)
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
	cancels := slices.Clone(c.batchStops[parentSessionID])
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
	var cancels []context.CancelFunc
	for _, list := range c.batchStops {
		cancels = append(cancels, list...)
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

func (c *subagentCoordinator) registerBatchCancel(parentSessionID string, cancel context.CancelFunc) {
	c.mu.Lock()
	c.batchStops[parentSessionID] = append(c.batchStops[parentSessionID], cancel)
	c.mu.Unlock()
}

func (c *subagentCoordinator) unregisterBatchCancel(parentSessionID string, _ context.CancelFunc) {
	c.mu.Lock()
	delete(c.batchStops, parentSessionID)
	c.mu.Unlock()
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

func resolveChildCapabilities(role store.AgentRole, parentMode config.ApprovalMode) (config.ApprovalMode, []string) {
	if role == store.AgentRoleCoder {
		if parentMode == "" {
			parentMode = config.ModeSandboxAuto
		}
		return parentMode, []string{
			"read_file",
			"search_files",
			"edit_file",
			"run_shell",
			"qwg_vault_query",
			"qwg_vault_status",
			"qwg_episodic_recover",
			"web_search",
			"web_fetch",
			"download_file",
		}
	}
	return config.ModeReadOnly, []string{
		"read_file",
		"search_files",
		"qwg_vault_query",
		"qwg_vault_status",
		"qwg_episodic_recover",
		"web_search",
		"web_fetch",
	}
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
	appendPromptSchemaSection(&sb, false, node.spec.Role, node.spec.OutputSchema)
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
	if run.OutputBlobID != nil {
		return *run.OutputSummary + "\n...[truncated at 8 KiB; inspect source files directly before claiming omissions]"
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
