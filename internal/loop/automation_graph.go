package loop

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
)

// GraphRunConfig configures one headless unattended execution graph run on an existing session.
type GraphRunConfig struct {
	SessionID      string
	AutomationID   string
	GroupID        string
	TriggerContext string
	Nodes          []store.GraphNodeSpec
	MaxSteps       int
	MaxTokensIn    int
	MaxTokensOut   int
	Grants         []store.SessionAllowRule
	BoundSecrets   []string
	OnActivity     func()
}

// GraphRunResult summarizes the terminal outcome of a headless ExecuteGraph call.
type GraphRunResult struct {
	SessionID      string
	GroupID        string
	Runs           []tools.DelegateRunSummary
	Edges          []tools.DelegateEdgeSummary
	AllSucceeded   bool
	FailedCount    int
	Summary        string
	TokensInput    int
	TokensOutput   int
	PermissionHits []string
	ErrorCode      string
	ErrorText      string
}

func boundSecretsOf(run *activeRun) []string {
	if run == nil {
		return nil
	}
	return run.boundSecrets
}

func automationIDOf(run *activeRun) string {
	if run == nil {
		return ""
	}
	return run.automationID
}

// ExecuteGraph runs a validated execution graph headlessly inside an unattended Seatbelt-sealed
// session using the dedicated automation semaphore (autoSem) so background jobs never starve
// interactive subagent slots.
func (m *Manager) ExecuteGraph(ctx context.Context, cfg GraphRunConfig) (GraphRunResult, error) {
	run, turnCtx, parentSess, groupID, specs, nodes, edges, err := m.prepareHeadlessGraphRun(ctx, cfg)
	if err != nil {
		return GraphRunResult{}, err
	}

	_ = m.store.UpdateSessionStatus(context.Background(), parentSess.ID, store.SessionRunning, store.PauseReasonNone, nil)
	m.subagents.emitSubagentStarted(parentSess.ID, groupID, nodes, edges)

	stopCancel := m.wireGraphContextCancel(ctx, parentSess.ID, run)
	results := m.subagents.runBatchDAG(turnCtx, run, parentSess, nodes, edges)
	if stopCancel != nil {
		stopCancel()
	}
	m.subagents.unlockGroup(parentSess.ID, groupID)
	if m.processes != nil {
		m.processes.KillSession(parentSess.ID)
	}

	out := m.buildGraphRunResult(parentSess.ID, groupID, specs, results, edges, nodes, ctx.Err())
	m.finalizeHeadlessGraphSession(parentSess.ID, run, &out)
	return out, nil
}

func (m *Manager) prepareHeadlessGraphRun(
	ctx context.Context,
	cfg GraphRunConfig,
) (*activeRun, context.Context, store.Session, string, []store.GraphNodeSpec, []*dagNode, []store.AgentEdge, error) {
	if m.subagents == nil {
		return nil, nil, store.Session{}, "", nil, nil, nil, errors.New("loop: subagent coordinator unavailable")
	}
	if strings.TrimSpace(cfg.SessionID) == "" || len(cfg.Nodes) == 0 {
		return nil, nil, store.Session{}, "", nil, nil, nil, errors.New("loop: ExecuteGraph requires session_id and at least one node")
	}
	specs, err := prepareHeadlessGraphSpecs(cfg)
	if err != nil {
		return nil, nil, store.Session{}, "", nil, nil, nil, err
	}
	parentSess, err := m.verifySessionAcceptsTurn(ctx, cfg.SessionID)
	if err != nil {
		return nil, nil, store.Session{}, "", nil, nil, nil, err
	}
	if err := checkReadOnlySpawnSpecs(parentSess.ApprovalMode, specs); err != nil {
		return nil, nil, store.Session{}, "", nil, nil, nil, err
	}
	baseIn, baseOut := m.tokenBaseline(ctx, cfg.SessionID)
	run, turnCtx, err := m.claimActiveRunWith(cfg.SessionID, func(r *activeRun) {
		r.unattended = true
		r.autopilot = true
		r.grants = slices.Clone(cfg.Grants)
		r.boundSecrets = slices.Clone(cfg.BoundSecrets)
		r.automationID = cfg.AutomationID
		r.onActivity = cfg.OnActivity
		r.tokenCapIn = cfg.MaxTokensIn
		r.tokenCapOut = cfg.MaxTokensOut
		r.tokenBaseIn = baseIn
		r.tokenBaseOut = baseOut
	})
	if err != nil {
		return nil, nil, store.Session{}, "", nil, nil, nil, err
	}
	groupID := strings.TrimSpace(cfg.GroupID)
	if groupID == "" {
		groupID = "auto_" + store.NewID()
	}
	if !m.subagents.tryLockGroup(parentSess.ID, groupID) {
		m.abortActiveRun(parentSess.ID, run)
		return nil, nil, store.Session{}, "", nil, nil, nil, ErrSessionBusy
	}
	nodes, edges, err := m.subagents.createBatchRecords(ctx, run, parentSess, groupID, 1, specs)
	if err != nil {
		m.subagents.unlockGroup(parentSess.ID, groupID)
		m.abortActiveRun(parentSess.ID, run)
		return nil, nil, store.Session{}, "", nil, nil, nil, err
	}
	return run, turnCtx, parentSess, groupID, specs, nodes, edges, nil
}

func (m *Manager) wireGraphContextCancel(ctx context.Context, sessionID string, run *activeRun) func() bool {
	if ctx == nil || ctx.Done() == nil {
		return nil
	}
	return context.AfterFunc(ctx, func() {
		run.stopReason.CompareAndSwap(nil, "shutdown")
		run.cancel()
		m.subagents.CancelParent(sessionID)
	})
}

func (m *Manager) finalizeHeadlessGraphSession(sessionID string, run *activeRun, out *GraphRunResult) {
	finalStatus := store.SessionIdle
	if out.ErrorCode != "" && out.ErrorCode != "CANCELLED" {
		finalStatus = store.SessionError
	}
	// Update persisted session status before releasing activeRuns so callers never race ErrSessionBusy.
	_ = m.store.UpdateSessionStatus(context.Background(), sessionID, finalStatus, store.PauseReasonNone, nil)
	m.abortActiveRun(sessionID, run)

	if run.redactor != nil {
		out.Summary = run.redactor.RedactString(out.Summary)
		out.ErrorText = run.redactor.RedactString(out.ErrorText)
		for i := range out.PermissionHits {
			out.PermissionHits[i] = run.redactor.RedactString(out.PermissionHits[i])
		}
		run.redactor.Clear()
	}
}

func prepareHeadlessGraphSpecs(cfg GraphRunConfig) ([]store.GraphNodeSpec, error) {
	specs := make([]store.GraphNodeSpec, len(cfg.Nodes))
	copy(specs, cfg.Nodes)
	for i := range specs {
		if specs[i].Fork {
			return nil, fmt.Errorf("%w: node %q: fork is not supported in headless automation graphs", store.ErrInvalidGraph, specs[i].NodeKey)
		}
	}
	if _, err := store.ValidateGraphSpecs(specs); err != nil {
		return nil, err
	}
	triggerCtx := strings.TrimSpace(cfg.TriggerContext)
	for i := range specs {
		if specs[i].Role == store.AgentRoleCode {
			continue
		}
		if specs[i].MaxSteps == 0 && cfg.MaxSteps > 0 {
			specs[i].MaxSteps = cfg.MaxSteps
		}
		if len(specs[i].DependsOn) == 0 && triggerCtx != "" {
			if strings.TrimSpace(specs[i].Context) != "" {
				specs[i].Context += "\n\n" + triggerCtx
			} else {
				specs[i].Context = triggerCtx
			}
		}
	}
	return specs, nil
}

func (m *Manager) buildGraphRunResult(
	sessionID, groupID string,
	specs []store.GraphNodeSpec,
	results []tools.DelegateRunSummary,
	edges []store.AgentEdge,
	nodes []*dagNode,
	parentCtxErr error,
) GraphRunResult {
	out := GraphRunResult{
		SessionID:    sessionID,
		GroupID:      groupID,
		Runs:         results,
		Edges:        toDelegateEdgeSummaries(nodes, edges),
		AllSucceeded: true,
	}

	hasDependent := make(map[string]bool, len(specs))
	for _, s := range specs {
		for _, dep := range s.DependsOn {
			hasDependent[dep] = true
		}
	}

	seenHits := make(map[string]struct{})
	addHit := func(hit string) {
		trimmed := strings.TrimSpace(hit)
		if trimmed == "" {
			return
		}
		if _, ok := seenHits[trimmed]; !ok {
			seenHits[trimmed] = struct{}{}
			out.PermissionHits = append(out.PermissionHits, trimmed)
		}
	}

	sinkSummaries, failMsgs, sawPolicy, sawBudget := summarizeGraphRuns(&out, results, hasDependent, addHit)
	m.collectChildGraphPermissionHits(nodes, addHit)
	applyGraphResultStatus(&out, len(results), sinkSummaries, failMsgs, sawPolicy, sawBudget, parentCtxErr)
	return out
}

func summarizeGraphRuns(
	out *GraphRunResult,
	results []tools.DelegateRunSummary,
	hasDependent map[string]bool,
	addHit func(string),
) (sinkSummaries, failMsgs []string, sawPolicy, sawBudget bool) {
	for _, r := range results {
		out.TokensInput += r.TokensInput
		out.TokensOutput += r.TokensOutput
		if r.Status != string(store.AgentRunSucceeded) {
			out.AllSucceeded = false
			out.FailedCount++
			if r.FailureClass == string(store.FailureClassBlockedPolicy) {
				sawPolicy = true
				addHit(fmt.Sprintf("code_node(%s): %s", r.NodeKey, r.Error))
			} else if r.FailureClass == string(store.FailureClassBudgetExhausted) {
				sawBudget = true
			}
			if r.Error != "" {
				failMsgs = append(failMsgs, fmt.Sprintf("%s: %s", r.NodeKey, r.Error))
			}
		} else if !hasDependent[r.NodeKey] && strings.TrimSpace(r.Summary) != "" {
			sinkSummaries = append(sinkSummaries, r.Summary)
		}
	}
	return sinkSummaries, failMsgs, sawPolicy, sawBudget
}

func (m *Manager) collectChildGraphPermissionHits(nodes []*dagNode, addHit func(string)) {
	bgCtx := context.Background()
	for _, n := range nodes {
		if n.run.ChildSessionID == "" {
			continue
		}
		if trs, err := m.store.ListToolRuns(bgCtx, n.run.ChildSessionID); err == nil {
			for _, hit := range collectPermissionHits(trs) {
				addHit(hit)
			}
		}
	}
}

func applyGraphResultStatus(
	out *GraphRunResult,
	nodeCount int,
	sinkSummaries, failMsgs []string,
	sawPolicy, sawBudget bool,
	parentCtxErr error,
) {
	switch {
	case parentCtxErr != nil:
		out.ErrorCode = "CANCELLED"
		out.ErrorText = parentCtxErr.Error()
		out.Summary = "Automation graph cancelled"
	case !out.AllSucceeded && sawBudget:
		out.ErrorCode = "GRAPH_BUDGET_EXHAUSTED"
		out.ErrorText = strings.Join(failMsgs, "; ")
		out.Summary = out.ErrorText
	case !out.AllSucceeded && sawPolicy:
		out.ErrorCode = "GRAPH_POLICY_BLOCKED"
		out.ErrorText = strings.Join(failMsgs, "; ")
		out.Summary = out.ErrorText
	case !out.AllSucceeded:
		out.ErrorCode = "GRAPH_FAILED"
		out.ErrorText = strings.Join(failMsgs, "; ")
		if out.ErrorText == "" {
			out.ErrorText = fmt.Sprintf("graph finished with %d failed/blocked node(s)", out.FailedCount)
		}
		out.Summary = out.ErrorText
	default:
		out.Summary = strings.TrimSpace(strings.Join(sinkSummaries, "\n\n"))
		if out.Summary == "" {
			out.Summary = fmt.Sprintf("Graph completed (%d node(s) succeeded)", nodeCount)
		}
	}
}
