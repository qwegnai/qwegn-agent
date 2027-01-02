package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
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
		maxAtt := max(spec.MaxAttempts, 1)
		if spec.OnFail != nil && spec.OnFail.MaxAttempts > maxAtt {
			// On-fail ceiling is capped by coder max_attempts when coder explicitly declares one.
			if spec.Role != store.AgentRoleCoder && spec.MaxAttempts == 0 {
				maxAtt = 1
			}
		}
		specJSON, _ := json.Marshal(delegateSpecToGraphSpec(spec))
		agentRun, err := c.mgr.store.CreateAgentRun(ctx, store.AgentRun{
			ID:              store.NewID(),
			ParentSessionID: parentSess.ID,
			ChildSessionID:  "",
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
			MaxAttempts:     maxAtt,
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
	if !c.tryLockGroup(groupID) {
		return tools.DelegateTaskResult{}, ErrSessionBusy
	}

	runs, err := c.mgr.store.ListAgentRunsByGroup(ctx, parentSess.ID, groupID)
	if err != nil {
		c.unlockGroup(groupID)
		return tools.DelegateTaskResult{}, err
	}
	allEdges, err := c.mgr.store.ListAgentEdges(ctx, parentSess.ID)
	if err != nil {
		c.unlockGroup(groupID)
		return tools.DelegateTaskResult{}, err
	}
	if hasActiveGroupRun(runs) {
		c.unlockGroup(groupID)
		return tools.DelegateTaskResult{}, ErrSessionBusy
	}

	nodes, edges, err := c.rebuildNodesForRetry(parentRun, parentSess, runs, allEdges)
	if err != nil {
		c.unlockGroup(groupID)
		return tools.DelegateTaskResult{}, err
	}
	st := buildDAGState(nodes, edges, parentRun)
	resetSet := collectTransitiveDescendants(targetKey, st.revAdj)
	resetSet[targetKey] = true

	for key := range resetSet {
		n := st.byKey[key]
		if n == nil {
			continue
		}
		archiveAndResetNode(ctx, c.mgr.store, n, n.run.Attempt+1)
	}

	if req.Wait {
		defer c.unlockGroup(groupID)
		results := c.runBatchDAGWithState(ctx, parentSess, nodes, edges, st, resetSet)
		return tools.DelegateTaskResult{
			Action:  "retry_branch",
			GroupID: groupID,
			Runs:    results,
			Edges:   toDelegateEdgeSummaries(nodes, edges),
		}, nil
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	c.registerBatchCancel(groupID, bgCancel)
	c.mgr.wg.Go(func() {
		defer c.unlockGroup(groupID)
		defer c.unregisterBatchCancel(groupID)
		defer bgCancel()
		c.runBatchDAGWithState(bgCtx, parentSess, nodes, edges, st, resetSet)
	})
	return tools.DelegateTaskResult{
		Action:  "retry_branch",
		GroupID: groupID,
		Runs:    summarizeNodes(nodes),
		Edges:   toDelegateEdgeSummaries(nodes, edges),
	}, nil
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
		var gs store.GraphNodeSpec
		if r.SpecJSON != "" && r.SpecJSON != "{}" {
			if err := json.Unmarshal([]byte(r.SpecJSON), &gs); err != nil {
				return nil, nil, fmt.Errorf("delegate_task: invalid persisted spec_json for %q: %w", r.NodeKey, err)
			}
		} else {
			gs = store.GraphNodeSpec{NodeKey: r.NodeKey, Role: r.Role, Goal: r.Goal, WorkspaceMode: r.WorkspaceMode}
		}
		spec := graphSpecToDelegateSpec(gs)
		_, allowed := resolveChildCapabilities(spec.Role, parentSess.ApprovalMode)
		runIDs[r.ID] = struct{}{}
		nodes = append(nodes, &dagNode{
			run:          r,
			spec:         spec,
			allowedTools: allowed,
			unattended:   parentRun != nil && parentRun.unattended,
			autopilot:    parentRun != nil && parentRun.autopilot,
			grants:       slices.Clone(grantsOf(parentRun)),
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
	edges []store.AgentEdge,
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

	c.cleanupUnreferencedEmptyWorktrees(nodes, edges)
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
		if st.started[key] {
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
			if st.remDeps[depKey] == 0 && !st.started[depKey] {
				next = append(next, depKey)
			}
		}
		// If a sibling check finished green while another check queued a defect on the same coder, flush when idle.
		return append(next, c.flushReadyCoalescedRetries(ctx, parentSessionID, st)...)
	}

	targetKey := st.onFailTarget[res.nodeKey]
	if targetKey != "" && res.run.FailureClass == store.FailureClassVerification {
		target := st.byKey[targetKey]
		maxAtt := effectiveMaxAttempts(target, st.onFailCeil[res.nodeKey])
		if target.run.Attempt < maxAtt && st.totalExecs < maxTotalNodeExecutions {
			st.pendingDefects[targetKey] = append(st.pendingDefects[targetKey], buildDefectEntry(res.run))
			st.settled[res.nodeKey] = true
			return c.flushReadyCoalescedRetries(ctx, parentSessionID, st)
		}
		res.run.FailureClass = store.FailureClassBudgetExhausted
		target.run.FailureClass = store.FailureClassNone
		_ = c.mgr.store.UpdateAgentRun(context.Background(), res.run)
		c.emitSubagentCompleted(parentSessionID, res.run)
		st.byKey[res.nodeKey].run = res.run
	}

	st.settled[res.nodeKey] = true
	c.blockDownstreamNodes(parentSessionID, res.nodeKey, st)
	return c.flushReadyCoalescedRetries(ctx, parentSessionID, st)
}

func (c *subagentCoordinator) flushReadyCoalescedRetries(
	ctx context.Context,
	parentSessionID string,
	st *dagExecState,
) []string {
	var relaunch []string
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
				c.blockDownstreamNodes(parentSessionID, d.NodeKey, st)
			}
			delete(st.pendingDefects, targetKey)
			continue
		}
		maxAtt := effectiveMaxAttempts(target, st.onFailCeil[defects[0].NodeKey])
		nextAttempt := target.run.Attempt + 1
		packetJSON := formatDefectPacket(targetKey, nextAttempt, maxAtt, defects)
		delete(st.pendingDefects, targetKey)

		// Archive and reset target + all transitive depends_on descendants (diamond-safe).
		archiveAndResetNode(ctx, c.mgr.store, target, nextAttempt)
		st.retryPrompt[targetKey] = packetJSON
		resetNodeFlags(targetKey, st)
		for dKey := range desc {
			dn := st.byKey[dKey]
			archiveAndResetNode(ctx, c.mgr.store, dn, dn.run.Attempt)
			resetNodeFlags(dKey, st)
			st.remDeps[dKey] = len(st.depsByKey[dKey])
		}
		st.remDeps[targetKey] = 0
		relaunch = append(relaunch, targetKey)
	}
	return relaunch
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

func (c *subagentCoordinator) cleanupUnreferencedEmptyWorktrees(nodes []*dagNode, _ []store.AgentEdge) {
	for _, n := range nodes {
		if n.run.WorktreePath == "" {
			continue
		}
		if diff, err := sandbox.DiffIsolatedWorkspace(n.run.WorktreePath); err == nil && !diff.HasChanges() {
			_ = sandbox.RemoveIsolatedWorkspace(n.run.WorktreePath)
			n.run.WorktreePath = ""
			_ = c.mgr.store.UpdateAgentRun(context.Background(), n.run)
		}
	}
}

func buildAttemptEntry(run store.AgentRun) store.AgentRunAttempt {
	entry := store.AgentRunAttempt{
		Attempt:      run.Attempt,
		Status:       run.Status,
		FailureClass: run.FailureClass,
		StepsUsed:    run.StepsUsed,
		TokensInput:  run.TokensInput,
		TokensOutput: run.TokensOutput,
	}
	if run.ErrorText != nil {
		entry.ErrorText = truncateUTF8Bytes(*run.ErrorText, 512)
	}
	if run.OutputSummary != nil {
		entry.OutputSummary = truncateUTF8Bytes(*run.OutputSummary, maxAttemptSummaryBytes)
	}
	if run.OutputBlobID != nil {
		entry.OutputBlobID = *run.OutputBlobID
	}
	if run.FinishedAt != nil {
		entry.FinishedAtMS = run.FinishedAt.UTC().UnixMilli()
	}
	return entry
}

func appendAttemptHistory(run *store.AgentRun) {
	if run.Status == store.AgentRunQueued {
		return
	}
	var history []store.AgentRunAttempt
	if run.AttemptsJSON != "" && run.AttemptsJSON != "[]" {
		_ = json.Unmarshal([]byte(run.AttemptsJSON), &history)
	}
	history = append(history, buildAttemptEntry(*run))
	if enc, err := json.Marshal(history); err == nil {
		run.AttemptsJSON = string(enc)
	}
}

func archiveAndResetNode(ctx context.Context, st SessionStore, node *dagNode, nextAttempt int) {
	appendAttemptHistory(&node.run)
	node.run.Attempt = max(nextAttempt, 1)
	node.run.Status = store.AgentRunQueued
	node.run.FailureClass = store.FailureClassNone
	node.run.ErrorText = nil
	node.run.OutputSummary = nil
	node.run.OutputBlobID = nil
	node.run.FinishedAt = nil
	_ = st.UpdateAgentRun(ctx, node.run)
}

func collectTransitiveDescendants(rootKey string, revAdj map[string][]string) map[string]bool {
	out := make(map[string]bool)
	queue := append([]string(nil), revAdj[rootKey]...)
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if out[cur] {
			continue
		}
		out[cur] = true
		queue = append(queue, revAdj[cur]...)
	}
	return out
}

func anyNodeInFlight(set, inFlight map[string]bool) bool {
	for k := range set {
		if inFlight[k] {
			return true
		}
	}
	return false
}

func resetNodeFlags(key string, st *dagExecState) {
	delete(st.started, key)
	delete(st.settled, key)
	delete(st.inFlight, key)
}

func effectiveMaxAttempts(target *dagNode, ceilOverride int) int {
	m := max(target.run.MaxAttempts, 1)
	if ceilOverride > 0 && ceilOverride < m {
		return ceilOverride
	}
	return m
}

func resolveWorkspaceFromDir(node *dagNode, byKey map[string]*dagNode) string {
	if node.spec.WorkspaceFrom == "" {
		return ""
	}
	up := byKey[node.spec.WorkspaceFrom]
	if up == nil {
		return ""
	}
	return up.run.WorktreePath
}

func nodeHasDownstreamRef(key string, st *dagExecState) bool {
	if len(st.revAdj[key]) > 0 {
		return true
	}
	for _, target := range st.onFailTarget {
		if target == key {
			return true
		}
	}
	return false
}

func hasActiveGroupRun(runs []store.AgentRun) bool {
	for _, r := range runs {
		if r.Status == store.AgentRunQueued || r.Status == store.AgentRunRunning {
			return true
		}
	}
	return false
}

func summarizeNodes(nodes []*dagNode) []tools.DelegateRunSummary {
	out := make([]tools.DelegateRunSummary, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, toDelegateRunSummary(n.run))
	}
	return out
}

func delegateSpecToGraphSpec(spec tools.DelegateTaskSpec) store.GraphNodeSpec {
	return store.GraphNodeSpec{
		NodeKey:       spec.NodeKey,
		Role:          spec.Role,
		Goal:          spec.Goal,
		Context:       spec.Context,
		Command:       spec.Command,
		ReadOnly:      spec.ReadOnly,
		TimeoutSec:    spec.TimeoutSec,
		WorkspaceMode: spec.WorkspaceMode,
		WorkspaceFrom: spec.WorkspaceFrom,
		DependsOn:     spec.DependsOn,
		Fork:          spec.Fork,
		MaxSteps:      spec.MaxSteps,
		MaxAttempts:   spec.MaxAttempts,
		OnFail:        spec.OnFail,
		OutputSchema:  spec.OutputSchema,
	}
}

func graphSpecToDelegateSpec(gs store.GraphNodeSpec) tools.DelegateTaskSpec {
	return tools.DelegateTaskSpec{
		NodeKey:       gs.NodeKey,
		Goal:          gs.Goal,
		Context:       gs.Context,
		Role:          gs.Role,
		Command:       gs.Command,
		ReadOnly:      gs.ReadOnly,
		TimeoutSec:    gs.TimeoutSec,
		DependsOn:     gs.DependsOn,
		MaxSteps:      gs.MaxSteps,
		MaxAttempts:   gs.MaxAttempts,
		WorkspaceMode: gs.WorkspaceMode,
		WorkspaceFrom: gs.WorkspaceFrom,
		Fork:          gs.Fork,
		OnFail:        gs.OnFail,
		OutputSchema:  gs.OutputSchema,
	}
}

func parseVerifierPassed(raw string) (passed bool, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false, errors.New("empty verifier output")
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return false, err
	}
	val, ok := obj["passed"]
	if !ok {
		return false, errors.New("verifier JSON missing 'passed' field")
	}
	b, ok := val.(bool)
	if !ok {
		return false, fmt.Errorf("verifier 'passed' must be boolean, got %T", val)
	}
	return b, nil
}
