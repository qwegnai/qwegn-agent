package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
	"github.com/qwegnai/qwegn-agent/internal/vault"
)

const (
	maxTotalNodeExecutions = 24
	maxDefectPacketBytes   = 4096
	maxAttemptSummaryBytes = 2048
)

type dagExecState struct {
	byKey          map[string]*dagNode
	byID           map[string]*dagNode
	depsByKey      map[string][]string
	revAdj         map[string][]string
	onFailTarget   map[string]string
	onFailCeil     map[string]int
	remDeps        map[string]int
	started        map[string]bool
	inFlight       map[string]bool
	settled        map[string]bool
	pendingDefects map[string][]defectEntry
	retryPrompt    map[string]string
	totalExecs     int
	budget         *groupTokenBudget
	parentRun      *activeRun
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
	for _, spec := range specs {
		_, allowed := resolveChildCapabilities(spec.Role, parentSess.ApprovalMode)
		specJSON, _ := json.Marshal(spec)
		agentRun, err := c.mgr.store.CreateAgentRun(ctx, store.AgentRun{
			ID:              store.NewID(),
			ParentSessionID: parentSess.ID,
			ParentRunID:     parentRunIDPtr,
			GroupID:         groupID,
			NodeKey:         spec.NodeKey,
			Role:            spec.Role,
			Goal:            spec.Goal,
			Depth:           depth,
			Status:          store.AgentRunQueued,
			WorkspaceMode:   spec.WorkspaceMode,
			SpecJSON:        string(specJSON),
			Attempt:         1,
			MaxAttempts:     max(spec.MaxAttempts, 1),
			AttemptsJSON:    "[]",
		})
		if err != nil {
			return nil, nil, err
		}
		n := &dagNode{
			run:          agentRun,
			spec:         spec,
			allowedTools: allowed,
			unattended:   parentRun != nil && parentRun.unattended,
			autopilot:    parentRun != nil && parentRun.autopilot,
			grants:       slices.Clone(grantsOf(parentRun)),
			boundSecrets: slices.Clone(boundSecretsOf(parentRun)),
			automationID: automationIDOf(parentRun),
		}
		nodes = append(nodes, n)
		byKey[spec.NodeKey] = n
	}

	edges, err := c.insertBatchEdges(ctx, parentSess.ID, nodes, byKey)
	if err != nil {
		return nil, nil, err
	}
	return nodes, edges, nil
}

func (c *subagentCoordinator) insertBatchEdges(
	ctx context.Context,
	parentSessionID string,
	nodes []*dagNode,
	byKey map[string]*dagNode,
) ([]store.AgentEdge, error) {
	edges := make([]store.AgentEdge, 0)
	for _, n := range nodes {
		for _, depKey := range n.spec.DependsOn {
			up := byKey[depKey]
			edge, err := c.mgr.store.CreateAgentEdge(ctx, store.AgentEdge{
				ParentSessionID: parentSessionID,
				FromRunID:       up.run.ID,
				ToRunID:         n.run.ID,
				EdgeKind:        store.EdgeKindDependsOn,
			})
			if err != nil {
				return nil, err
			}
			edges = append(edges, edge)
		}
		if n.spec.OnFail != nil && n.spec.OnFail.RetryTarget != "" {
			target := byKey[n.spec.OnFail.RetryTarget]
			edge, err := c.mgr.store.CreateAgentEdge(ctx, store.AgentEdge{
				ParentSessionID: parentSessionID,
				FromRunID:       n.run.ID,
				ToRunID:         target.run.ID,
				EdgeKind:        store.EdgeKindOnFail,
			})
			if err != nil {
				return nil, err
			}
			edges = append(edges, edge)
		}
	}
	return edges, nil
}

// RetrySubagentBranch restarts a failed/cancelled/blocked node and its transitive
// depends_on descendants asynchronously without spawning a parent LLM turn.
func (m *Manager) RetrySubagentBranch(ctx context.Context, runID string) (SubagentRetryDTO, error) {
	if m.subagents == nil {
		return tools.DelegateTaskResult{}, errors.New("subagent coordinator unavailable")
	}
	run, err := m.store.GetAgentRun(ctx, runID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return tools.DelegateTaskResult{}, ErrSubagentNotFound
		}
		return tools.DelegateTaskResult{}, err
	}
	parentSess, err := m.store.GetSession(ctx, run.ParentSessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return tools.DelegateTaskResult{}, ErrSubagentNotFound
		}
		return tools.DelegateTaskResult{}, err
	}
	m.mu.Lock()
	_, busy := m.activeRuns[parentSess.ID]
	m.mu.Unlock()
	if busy {
		return tools.DelegateTaskResult{}, ErrSessionBusy
	}
	syntheticParent := &activeRun{
		sessionID:  parentSess.ID,
		autopilot:  ResolveSessionAutopilot(parentSess.ParamsJSON).Enabled,
		unattended: false,
		redactor:   vault.NewSessionRedactor(),
	}
	return m.subagents.handleRetryBranch(ctx, syntheticParent, parentSess, tools.DelegateTaskRequest{
		Action:     "retry_branch",
		SubagentID: runID,
		Wait:       false,
	})
}

func (c *subagentCoordinator) handleRetryBranch(
	ctx context.Context,
	parentRun *activeRun,
	parentSess store.Session,
	req tools.DelegateTaskRequest,
) (tools.DelegateTaskResult, error) {
	groupID, targetKey, err := c.resolveRetryTarget(ctx, parentSess.ID, req)
	if err != nil {
		return tools.DelegateTaskResult{}, err
	}
	if !c.tryLockGroup(parentSess.ID, groupID) {
		return tools.DelegateTaskResult{}, ErrSessionBusy
	}

	nodes, edges, st, resetSet, err := c.prepareRetryBranch(ctx, parentRun, parentSess, groupID, targetKey)
	if err != nil {
		c.unlockGroup(parentSess.ID, groupID)
		return tools.DelegateTaskResult{}, err
	}
	c.emitSubagentStarted(parentSess.ID, groupID, nodes, edges)

	if req.Wait {
		defer c.unlockGroup(parentSess.ID, groupID)
		results := c.runBatchDAGWithState(ctx, parentSess, nodes, edges, st, resetSet)
		return tools.DelegateTaskResult{
			Action:  "retry_branch",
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
		c.runBatchDAGWithState(bgCtx, parentSess, nodes, edges, st, resetSet)
	})
	return tools.DelegateTaskResult{
		Action:  "retry_branch",
		GroupID: groupID,
		Runs:    initialRuns,
		Edges:   initialEdges,
	}, nil
}

func (c *subagentCoordinator) prepareRetryBranch(
	ctx context.Context,
	parentRun *activeRun,
	parentSess store.Session,
	groupID, targetKey string,
) ([]*dagNode, []store.AgentEdge, *dagExecState, map[string]bool, error) {
	runs, err := c.mgr.store.ListAgentRunsByGroup(ctx, parentSess.ID, groupID)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	allEdges, err := c.mgr.store.ListAgentEdges(ctx, parentSess.ID)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if hasActiveGroupRun(runs) {
		return nil, nil, nil, nil, ErrSessionBusy
	}

	nodes, edges, err := c.rebuildNodesForRetry(parentRun, parentSess, runs, allEdges)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	st := buildDAGState(nodes, edges, parentRun)
	resetSet := collectTransitiveDescendants(targetKey, st.revAdj)
	resetSet[targetKey] = true

	if err := c.validateRetryBranchPreconditions(ctx, parentSess, st, resetSet); err != nil {
		return nil, nil, nil, nil, err
	}
	for key := range resetSet {
		n := st.byKey[key]
		if n == nil {
			continue
		}
		archiveAndResetNode(ctx, c.mgr.store, n, 1)
	}
	return nodes, edges, st, resetSet, nil
}

func (c *subagentCoordinator) validateRetryBranchPreconditions(
	ctx context.Context,
	parentSess store.Session,
	st *dagExecState,
	resetSet map[string]bool,
) error {
	var specs []tools.DelegateTaskSpec
	for key := range resetSet {
		n := st.byKey[key]
		if n == nil {
			continue
		}
		specs = append(specs, n.spec)
		for _, depKey := range st.depsByKey[key] {
			if resetSet[depKey] {
				continue
			}
			up := st.byKey[depKey]
			if up == nil || up.run.Status != store.AgentRunSucceeded {
				return fmt.Errorf("delegate_task: cannot retry %q while upstream dependency %q is not succeeded", key, depKey)
			}
		}
		if err := validateNodeWorktreeExists(n, st.byKey); err != nil {
			return err
		}
		if n.run.ChildSessionID != "" {
			if childSess, err := c.mgr.store.GetSession(ctx, n.run.ChildSessionID); err == nil && modeRank(parentSess.ApprovalMode) < modeRank(childSess.ApprovalMode) {
				mode := parentSess.ApprovalMode
				_, _ = c.mgr.store.UpdateSession(ctx, childSess.ID, store.SessionPatch{ApprovalMode: &mode})
			}
		}
	}
	return checkReadOnlySpawnSpecs(parentSess.ApprovalMode, specs)
}

func validateNodeWorktreeExists(n *dagNode, byKey map[string]*dagNode) error {
	if n.spec.WorkspaceMode == "worktree" && n.run.ChildSessionID != "" {
		if n.run.WorktreePath == "" {
			return fmt.Errorf("delegate_task: WORKTREE_MISSING: coder %q worktree was already merged or removed", n.spec.NodeKey)
		}
		if _, err := os.Stat(n.run.WorktreePath); err != nil {
			return fmt.Errorf("delegate_task: WORKTREE_MISSING: coder %q worktree unavailable: %w", n.spec.NodeKey, err)
		}
	}
	if n.spec.WorkspaceFrom != "" {
		up := byKey[n.spec.WorkspaceFrom]
		if up == nil || up.run.WorktreePath == "" {
			return fmt.Errorf("delegate_task: WORKTREE_MISSING: workspace_from %q has no active worktree", n.spec.WorkspaceFrom)
		}
		if _, err := os.Stat(up.run.WorktreePath); err != nil {
			return fmt.Errorf("delegate_task: WORKTREE_MISSING: workspace_from %q unavailable: %w", n.spec.WorkspaceFrom, err)
		}
	}
	return nil
}

func modeRank(m config.ApprovalMode) int {
	switch m {
	case config.ModeReadOnly:
		return 0
	case config.ModeAsk:
		return 1
	case config.ModeSandboxAuto, config.ModeAuto:
		return 2
	case config.ModeFullAccess:
		return 3
	default:
		return 1
	}
}

func (c *subagentCoordinator) resolveRetryTarget(ctx context.Context, parentSessionID string, req tools.DelegateTaskRequest) (groupID, nodeKey string, err error) {
	if req.SubagentID != "" {
		run, getErr := c.mgr.store.GetAgentRun(ctx, req.SubagentID)
		if getErr != nil {
			if errors.Is(getErr, store.ErrNotFound) {
				return "", "", ErrSubagentNotFound
			}
			return "", "", getErr
		}
		if run.ParentSessionID != parentSessionID {
			return "", "", ErrSubagentNotFound
		}
		return run.GroupID, run.NodeKey, nil
	}
	runs, err := c.mgr.store.ListAgentRunsByGroup(ctx, parentSessionID, req.GroupID)
	if err != nil {
		return "", "", err
	}
	for _, r := range runs {
		if r.NodeKey == req.NodeKey {
			return req.GroupID, req.NodeKey, nil
		}
	}
	return "", "", ErrSubagentNotFound
}

func (c *subagentCoordinator) rebuildNodesForRetry(
	parentRun *activeRun,
	parentSess store.Session,
	runs []store.AgentRun,
	allEdges []store.AgentEdge,
) ([]*dagNode, []store.AgentEdge, error) {
	runIDs := make(map[string]struct{}, len(runs))
	nodes := make([]*dagNode, 0, len(runs))
	for _, r := range runs {
		var spec tools.DelegateTaskSpec
		if r.SpecJSON != "" && r.SpecJSON != "{}" {
			if err := json.Unmarshal([]byte(r.SpecJSON), &spec); err != nil {
				return nil, nil, fmt.Errorf("delegate_task: invalid persisted spec_json for %q: %w", r.NodeKey, err)
			}
		} else {
			spec = store.GraphNodeSpec{NodeKey: r.NodeKey, Role: r.Role, Goal: r.Goal, WorkspaceMode: r.WorkspaceMode}
		}
		_, allowed := resolveChildCapabilities(spec.Role, parentSess.ApprovalMode)
		runIDs[r.ID] = struct{}{}
		nodes = append(nodes, &dagNode{
			run:          r,
			spec:         spec,
			allowedTools: allowed,
			unattended:   parentRun != nil && parentRun.unattended,
			autopilot:    parentRun != nil && parentRun.autopilot,
			grants:       slices.Clone(grantsOf(parentRun)),
			boundSecrets: slices.Clone(boundSecretsOf(parentRun)),
			automationID: automationIDOf(parentRun),
		})
	}
	edges := make([]store.AgentEdge, 0)
	for _, e := range allEdges {
		if _, okF := runIDs[e.FromRunID]; okF {
			if _, okT := runIDs[e.ToRunID]; okT {
				edges = append(edges, e)
			}
		}
	}
	return nodes, edges, nil
}

func (c *subagentCoordinator) runBatchDAG(
	ctx context.Context,
	parentRun *activeRun,
	parentSess store.Session,
	nodes []*dagNode,
	edges []store.AgentEdge,
) []tools.DelegateRunSummary {
	st := buildDAGState(nodes, edges, parentRun)
	return c.runBatchDAGWithState(ctx, parentSess, nodes, edges, st, nil)
}

func (c *subagentCoordinator) runBatchDAGWithState(
	ctx context.Context,
	parentSess store.Session,
	nodes []*dagNode,
	_ []store.AgentEdge,
	st *dagExecState,
	resetOnly map[string]bool,
) []tools.DelegateRunSummary {
	ready := seedReadyNodes(nodes, st, resetOnly)
	doneCh := make(chan dagStepResult, max(len(nodes), 1))

	for len(st.settled) < len(nodes) {
		ready = c.launchReadyNodes(ctx, parentSess, ready, st, doneCh)
		if len(st.inFlight) == 0 {
			break
		}
		res := <-doneCh
		delete(st.inFlight, res.nodeKey)
		st.byKey[res.nodeKey].run = res.run

		nextReady := c.handleDAGNodeCompletion(ctx, parentSess.ID, res, st)
		ready = append(ready, nextReady...)
	}

	c.cleanupBatchWorktrees(nodes)
	return summarizeNodes(nodes)
}

func seedReadyNodes(nodes []*dagNode, st *dagExecState, resetOnly map[string]bool) []string {
	var ready []string
	for _, n := range nodes {
		k := n.spec.NodeKey
		if resetOnly != nil && !resetOnly[k] {
			st.started[k] = true
			st.settled[k] = true
			continue
		}
		depsLeft := 0
		for _, depKey := range st.depsByKey[k] {
			if resetOnly == nil || resetOnly[depKey] {
				depsLeft++
			}
		}
		st.remDeps[k] = depsLeft
		if depsLeft == 0 {
			ready = append(ready, k)
		}
	}
	return ready
}

func buildDAGState(nodes []*dagNode, edges []store.AgentEdge, parentRun *activeRun) *dagExecState {
	st := &dagExecState{
		byKey:          make(map[string]*dagNode, len(nodes)),
		byID:           make(map[string]*dagNode, len(nodes)),
		depsByKey:      make(map[string][]string, len(nodes)),
		revAdj:         make(map[string][]string, len(nodes)),
		onFailTarget:   make(map[string]string),
		onFailCeil:     make(map[string]int),
		remDeps:        make(map[string]int, len(nodes)),
		started:        make(map[string]bool, len(nodes)),
		inFlight:       make(map[string]bool, len(nodes)),
		settled:        make(map[string]bool, len(nodes)),
		pendingDefects: make(map[string][]defectEntry),
		retryPrompt:    make(map[string]string),
		budget:         newGroupTokenBudget(parentRun),
		parentRun:      parentRun,
	}
	for _, n := range nodes {
		st.byKey[n.spec.NodeKey] = n
		st.byID[n.run.ID] = n
		if n.spec.OnFail != nil && n.spec.OnFail.RetryTarget != "" {
			st.onFailTarget[n.spec.NodeKey] = n.spec.OnFail.RetryTarget
			st.onFailCeil[n.spec.NodeKey] = n.spec.OnFail.MaxAttempts
		}
	}
	for _, e := range edges {
		if e.EdgeKind != "" && e.EdgeKind != store.EdgeKindDependsOn {
			continue
		}
		fromNode := st.byID[e.FromRunID]
		toNode := st.byID[e.ToRunID]
		if fromNode != nil && toNode != nil {
			st.depsByKey[toNode.spec.NodeKey] = append(st.depsByKey[toNode.spec.NodeKey], fromNode.spec.NodeKey)
			st.revAdj[fromNode.spec.NodeKey] = append(st.revAdj[fromNode.spec.NodeKey], toNode.spec.NodeKey)
		}
	}
	return st
}

func (c *subagentCoordinator) launchReadyNodes(
	ctx context.Context,
	parentSess store.Session,
	ready []string,
	st *dagExecState,
	doneCh chan<- dagStepResult,
) []string {
	for _, key := range ready {
		if st.started[key] || st.remDeps[key] > 0 {
			continue
		}
		if st.totalExecs >= maxTotalNodeExecutions {
			c.markBudgetExhausted(parentSess.ID, st.byKey[key], st)
			continue
		}
		st.started[key] = true
		st.inFlight[key] = true
		st.totalExecs++
		node := st.byKey[key]
		wsFromDir := resolveWorkspaceFromDir(node, st.byKey)
		var prompt string
		if node.spec.Role != store.AgentRoleCode {
			if override, ok := st.retryPrompt[key]; ok && override != "" {
				prompt = override
				delete(st.retryPrompt, key)
			} else {
				prompt = composeSubagentPrompt(node, st.byKey)
			}
		}
		hasOnFail := st.onFailTarget[key] != ""
		deferEmptyCleanup := nodeHasDownstreamRef(key, st)
		parentRun := st.parentRun
		budget := st.budget
		c.mgr.wg.Go(func() {
			finalRun := c.executeDAGNode(ctx, parentSess, node, parentRun, budget, wsFromDir, prompt, hasOnFail, deferEmptyCleanup)
			doneCh <- dagStepResult{nodeKey: key, run: finalRun}
		})
	}
	return nil
}

func (c *subagentCoordinator) executeDAGNode(
	ctx context.Context,
	parentSess store.Session,
	node *dagNode,
	parentRun *activeRun,
	budget *groupTokenBudget,
	wsFromDir, prompt string,
	hasOnFail, deferEmptyCleanup bool,
) store.AgentRun {
	if node.spec.Role == store.AgentRoleCode {
		execDir := parentSess.WorkspacePath
		if node.spec.WorkspaceFrom != "" {
			execDir = wsFromDir
		}
		return c.executeCodeNode(ctx, parentRun, parentSess, node, execDir)
	}

	if err := c.ensureChildSessionReady(ctx, parentSess, node, wsFromDir); err != nil {
		return c.finalizeFailedChild(parentSess.ID, node.run, err.Error())
	}
	return c.executeNodeWithSemaphore(ctx, parentSess, node, prompt, budget, hasOnFail, deferEmptyCleanup)
}

func (c *subagentCoordinator) ensureChildSessionReady(
	ctx context.Context,
	parentSess store.Session,
	node *dagNode,
	wsFromDir string,
) error {
	if node.run.ChildSessionID != "" {
		return nil
	}
	childMode, _ := resolveChildCapabilities(node.spec.Role, parentSess.ApprovalMode)
	childSess, worktreeDir, err := c.prepareChildWorkspaceAndSession(ctx, parentSess, node.spec, node.run.ID, childMode, wsFromDir)
	if err != nil {
		return err
	}
	node.run.ChildSessionID = childSess.ID
	node.run.WorktreePath = worktreeDir
	return c.mgr.store.UpdateAgentRun(ctx, node.run)
}

func (c *subagentCoordinator) handleDAGNodeCompletion(
	ctx context.Context,
	parentSessionID string,
	res dagStepResult,
	st *dagExecState,
) []string {
	if res.run.Status == store.AgentRunSucceeded {
		st.settled[res.nodeKey] = true
		var next []string
		for _, depKey := range st.revAdj[res.nodeKey] {
			st.remDeps[depKey]--
			if st.remDeps[depKey] == 0 && !st.started[depKey] && !isDescendantOfPendingRetry(depKey, st) {
				next = append(next, depKey)
			}
		}
		relaunch, resetSet := c.flushReadyCoalescedRetries(ctx, parentSessionID, st)
		return append(filterNotInSet(next, resetSet), relaunch...)
	}

	targetKey := st.onFailTarget[res.nodeKey]
	if targetKey != "" && res.run.FailureClass == store.FailureClassVerification {
		target := st.byKey[targetKey]
		maxAtt := effectiveMaxAttempts(target, st.onFailCeil[res.nodeKey])
		if target.run.Attempt < maxAtt && st.totalExecs < maxTotalNodeExecutions {
			st.pendingDefects[targetKey] = append(st.pendingDefects[targetKey], buildDefectEntry(res.run))
			st.settled[res.nodeKey] = true
			relaunch, _ := c.flushReadyCoalescedRetries(ctx, parentSessionID, st)
			return relaunch
		}
		if maxAtt > 1 || st.totalExecs >= maxTotalNodeExecutions {
			res.run.FailureClass = store.FailureClassBudgetExhausted
			_ = c.mgr.store.UpdateAgentRun(context.Background(), res.run)
			c.emitSubagentCompleted(parentSessionID, res.run)
			st.byKey[res.nodeKey].run = res.run
		}
	}

	st.settled[res.nodeKey] = true
	c.blockDownstreamNodes(parentSessionID, res.nodeKey, st)
	relaunch, _ := c.flushReadyCoalescedRetries(ctx, parentSessionID, st)
	return relaunch
}

func (c *subagentCoordinator) flushReadyCoalescedRetries(
	ctx context.Context,
	parentSessionID string,
	st *dagExecState,
) (relaunch []string, allReset map[string]bool) {
	allReset = make(map[string]bool)
	for targetKey, defects := range st.pendingDefects {
		if len(defects) == 0 {
			continue
		}
		desc := collectTransitiveDescendants(targetKey, st.revAdj)
		if anyNodeInFlight(desc, st.inFlight) {
			continue
		}
		target := st.byKey[targetKey]
		if st.totalExecs >= maxTotalNodeExecutions {
			for _, d := range defects {
				if dn := st.byKey[d.NodeKey]; dn != nil && dn.run.Status == store.AgentRunFailed {
					dn.run.FailureClass = store.FailureClassBudgetExhausted
					_ = c.mgr.store.UpdateAgentRun(context.Background(), dn.run)
					c.emitSubagentCompleted(parentSessionID, dn.run)
				}
				c.blockDownstreamNodes(parentSessionID, d.NodeKey, st)
			}
			delete(st.pendingDefects, targetKey)
			continue
		}
		maxAtt := resolveCoalescedMaxAttempts(target, defects, st.onFailCeil)
		nextAttempt := target.run.Attempt + 1
		packetJSON := formatDefectPacket(targetKey, nextAttempt, maxAtt, defects)
		delete(st.pendingDefects, targetKey)

		resetScope := make(map[string]bool, len(desc)+1)
		resetScope[targetKey] = true
		for dKey := range desc {
			resetScope[dKey] = true
			allReset[dKey] = true
		}
		allReset[targetKey] = true

		archiveAndResetNode(ctx, c.mgr.store, target, nextAttempt)
		st.retryPrompt[targetKey] = packetJSON
		resetNodeFlags(targetKey, st)
		st.remDeps[targetKey] = 0
		c.resetRetryDescendants(ctx, parentSessionID, desc, resetScope, st)
		resetNodes := make([]*dagNode, 0, len(desc)+1)
		resetNodes = append(resetNodes, target)
		for dKey := range desc {
			if dn := st.byKey[dKey]; dn != nil {
				resetNodes = append(resetNodes, dn)
			}
		}
		c.emitSubagentStarted(parentSessionID, target.run.GroupID, resetNodes, nil)
		relaunch = append(relaunch, targetKey)
	}
	return relaunch, allReset
}

func (c *subagentCoordinator) resetRetryDescendants(
	ctx context.Context,
	parentSessionID string,
	desc, resetScope map[string]bool,
	st *dagExecState,
) {
	for dKey := range desc {
		dn := st.byKey[dKey]
		extFailed := ""
		depsLeft := 0
		for _, depKey := range st.depsByKey[dKey] {
			if resetScope[depKey] {
				depsLeft++
				continue
			}
			if !st.settled[depKey] {
				depsLeft++
				continue
			}
			if up := st.byKey[depKey]; up == nil || up.run.Status != store.AgentRunSucceeded {
				extFailed = depKey
			}
		}
		if extFailed != "" {
			st.started[dKey] = true
			st.settled[dKey] = true
			now := c.mgr.nowFn().UTC()
			msg := fmt.Sprintf("blocked by failed upstream task %q", extFailed)
			dn.run.Status = store.AgentRunBlocked
			dn.run.FailureClass = store.FailureClassNone
			dn.run.ErrorText = &msg
			dn.run.FinishedAt = &now
			_ = c.mgr.store.UpdateAgentRun(ctx, dn.run)
			c.emitSubagentCompleted(parentSessionID, dn.run)
			continue
		}
		archiveAndResetNode(ctx, c.mgr.store, dn, dn.run.Attempt+1)
		resetNodeFlags(dKey, st)
		st.remDeps[dKey] = depsLeft
	}
}

func (c *subagentCoordinator) markBudgetExhausted(parentSessionID string, node *dagNode, st *dagExecState) {
	now := c.mgr.nowFn().UTC()
	msg := fmt.Sprintf("graph reached max node execution cap (%d)", maxTotalNodeExecutions)
	node.run.Status = store.AgentRunFailed
	node.run.FailureClass = store.FailureClassBudgetExhausted
	node.run.ErrorText = &msg
	node.run.FinishedAt = &now
	_ = c.mgr.store.UpdateAgentRun(context.Background(), node.run)
	c.emitSubagentCompleted(parentSessionID, node.run)
	st.started[node.spec.NodeKey] = true
	st.settled[node.spec.NodeKey] = true
	c.blockDownstreamNodes(parentSessionID, node.spec.NodeKey, st)
}

func (c *subagentCoordinator) blockDownstreamNodes(parentSessionID, failedKey string, st *dagExecState) {
	queue := append([]string(nil), st.revAdj[failedKey]...)
	for len(queue) > 0 {
		curKey := queue[0]
		queue = queue[1:]
		if st.started[curKey] || st.settled[curKey] {
			continue
		}
		st.started[curKey] = true
		st.settled[curKey] = true
		node := st.byKey[curKey]
		now := c.mgr.nowFn().UTC()
		msg := fmt.Sprintf("blocked by failed upstream task %q", failedKey)
		node.run.Status = store.AgentRunBlocked
		node.run.FailureClass = store.FailureClassNone
		node.run.ErrorText = &msg
		node.run.FinishedAt = &now
		_ = c.mgr.store.UpdateAgentRun(context.Background(), node.run)
		c.emitSubagentCompleted(parentSessionID, node.run)
		queue = append(queue, st.revAdj[curKey]...)
	}
}

func (c *subagentCoordinator) cleanupBatchWorktrees(nodes []*dagNode) {
	for _, n := range nodes {
		if n.run.WorktreePath == "" {
			continue
		}
		if n.run.Status == store.AgentRunCancelled {
			_ = sandbox.RemoveIsolatedWorkspace(n.run.WorktreePath)
			n.run.WorktreePath = ""
			_ = c.mgr.store.UpdateAgentRun(context.Background(), n.run)
			continue
		}
		if diff, err := sandbox.DiffIsolatedWorkspace(n.run.WorktreePath); err == nil && !diff.HasChanges() {
			_ = sandbox.RemoveIsolatedWorkspace(n.run.WorktreePath)
			n.run.WorktreePath = ""
			_ = c.mgr.store.UpdateAgentRun(context.Background(), n.run)
		}
	}
}
