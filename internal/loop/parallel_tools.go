package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/policy"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
)

const maxParallelToolCalls = 6

type batchPolicyEvaluator interface {
	EvaluateBatch(ctx context.Context, reqs []policy.EvalRequest) ([]policy.EvalResult, error)
}

type batchToolExecutor interface {
	ExecuteRaw(ctx context.Context, env tools.ExecEnv, name string, args json.RawMessage) (tools.Output, error)
	FinalizeBatchOutputs(ctx context.Context, goal string, items []tools.RawExecutionItem) ([]tools.BudgetedOutput, error)
}

type preparedToolCall struct {
	tc      engine.ToolCall
	allowed bool
	known   bool
	tool    tools.Tool
	evalReq policy.EvalRequest
	evalRes policy.EvalResult
	evalErr error
}

type parallelItemSlot struct {
	item      preparedToolCall
	toolRun   store.ToolRun
	created   bool
	rawOut    tools.Output
	budgeted  tools.BudgetedOutput
	execErr   error
	skipFinal bool
}

func isBackgroundShellArgs(rawArgs string) bool {
	trimmed := strings.TrimSpace(rawArgs)
	if trimmed == "" {
		return false
	}
	var parsed struct {
		Background bool `json:"background"`
	}
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return true
	}
	return parsed.Background
}

func isToolCallConcurrencySafe(tool tools.Tool, tc engine.ToolCall, evalRes policy.EvalResult) bool {
	if tool == nil || evalRes.Decision != policy.DecisionAllow {
		return false
	}
	if tool.ConcurrencySafe(json.RawMessage(tc.Function.Arguments)) {
		return true
	}
	return tc.Function.Name == "run_shell" && evalRes.ConcurrencySafe && !isBackgroundShellArgs(tc.Function.Arguments)
}

func isSubagentToolAllowed(run *activeRun, toolName string) bool {
	return run == nil || run.allowedTools == nil || slices.Contains(run.allowedTools, toolName)
}

func findParallelBatchEnd(items []preparedToolCall, start int) int {
	end := start
	for end < len(items) {
		it := items[end]
		if !it.allowed || !it.known || it.evalErr != nil || !isToolCallConcurrencySafe(it.tool, it.tc, it.evalRes) {
			break
		}
		end++
	}
	return end
}

func (m *Manager) prepareStepWave(ctx context.Context, run *activeRun, sess store.Session, toolCalls []engine.ToolCall, userGoal string) []preparedToolCall {
	prepared := make([]preparedToolCall, len(toolCalls))
	rules := m.loadEffectiveAllowRules(ctx, run, sess)

	evalIndices := make([]int, 0, len(toolCalls))
	evalReqs := make([]policy.EvalRequest, 0, len(toolCalls))
	for i, tc := range toolCalls {
		p := preparedToolCall{tc: tc, allowed: isSubagentToolAllowed(run, tc.Function.Name)}
		if p.allowed {
			tool, known := m.tools.Get(tc.Function.Name)
			p.tool = tool
			p.known = known
			if known {
				req := m.buildPolicyEvalRequestWithRules(run, sess, tool, tc, rules, userGoal)
				p.evalReq = req
				evalIndices = append(evalIndices, i)
				evalReqs = append(evalReqs, req)
			}
		}
		prepared[i] = p
	}

	m.evaluatePreparedRequests(ctx, prepared, evalIndices, evalReqs)
	return prepared
}

func (m *Manager) evaluatePreparedRequests(
	ctx context.Context,
	prepared []preparedToolCall,
	evalIndices []int,
	evalReqs []policy.EvalRequest,
) {
	if len(evalReqs) == 0 {
		return
	}
	if bpe, ok := m.policy.(batchPolicyEvaluator); ok && len(evalReqs) > 1 {
		results, err := bpe.EvaluateBatch(ctx, evalReqs)
		if err == nil && len(results) == len(evalIndices) {
			for k, idx := range evalIndices {
				prepared[idx].evalRes = results[k]
			}
			return
		}
		if err != nil {
			for _, idx := range evalIndices {
				prepared[idx].evalErr = err
			}
			return
		}
	}
	for k, idx := range evalIndices {
		res, err := m.policy.Evaluate(ctx, evalReqs[k])
		prepared[idx].evalRes = res
		prepared[idx].evalErr = err
	}
}

func (m *Manager) runStepToolsMulti(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	assistantMsgID, userGoal string,
	maxSteps, budget, maxConsecErrors int,
	toolCalls []engine.ToolCall,
	consecToolErrors *int,
) (paused, stopped bool) {
	var (
		wave      []preparedToolCall
		waveSess  store.Session
		waveBase  int
		needsEval = true
	)

	for idx := 0; idx < len(toolCalls); {
		if ctx.Err() != nil {
			return false, true
		}
		freshSess := sess
		if fresh, err := m.store.GetSession(ctx, sess.ID); err == nil {
			freshSess = fresh
		}
		if needsEval || freshSess.ApprovalMode != waveSess.ApprovalMode || freshSess.ParamsJSON != waveSess.ParamsJSON {
			waveSess = freshSess
			wave = m.prepareStepWave(ctx, run, waveSess, toolCalls[idx:], userGoal)
			waveBase = idx
			needsEval = false
		}

		rel := idx - waveBase
		relEnd := findParallelBatchEnd(wave, rel)
		if relEnd-rel >= 2 {
			p, s := m.executeParallelToolBatch(ctx, run, waveSess, assistantMsgID, userGoal, maxSteps, budget, wave[rel:relEnd], maxConsecErrors, consecToolErrors)
			if s || p {
				return p, s
			}
			idx += relEnd - rel
			continue
		}

		toolErrored, triggeredApproval := m.runSinglePreparedItem(ctx, run, waveSess, assistantMsgID, userGoal, maxSteps, budget, wave[rel])
		if ctx.Err() != nil {
			return false, true
		}
		if triggeredApproval {
			needsEval = true
		}
		if pause := updateToolErrorStreak(run, toolErrored, maxConsecErrors, consecToolErrors); pause {
			return true, false
		}
		idx++
	}
	return false, false
}

func (m *Manager) runSinglePreparedItem(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	assistantMsgID, userGoal string,
	maxSteps, budget int,
	it preparedToolCall,
) (toolErrored, triggeredApproval bool) {
	if !it.allowed {
		m.enforceSubagentToolAllowlist(ctx, run, sess.ID, it.tc)
		return true, false
	}
	return m.executePreparedToolCall(ctx, run, sess, assistantMsgID, userGoal, maxSteps, budget, it.tc, it.tool, it.known, it.evalReq, it.evalRes, it.evalErr)
}

func updateToolErrorStreak(run *activeRun, toolErrored bool, maxConsecErrors int, consecToolErrors *int) bool {
	if run.ap.takeIdenticalFailDetail() != "" {
		return true
	}
	if toolErrored {
		*consecToolErrors++
		return *consecToolErrors >= maxConsecErrors
	}
	*consecToolErrors = 0
	return false
}

func (m *Manager) executeParallelToolBatch(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	assistantMsgID, userGoal string,
	maxSteps, budget int,
	items []preparedToolCall,
	maxConsecErrors int,
	consecToolErrors *int,
) (paused, stopped bool) {
	slots := m.createParallelToolSlots(ctx, run, sess, assistantMsgID, items)
	settings := m.settings.Get()
	// The batch shares one jail, so widen it when any slot was cleared for host execution.
	batchHostExec := false
	for _, it := range items {
		if it.evalRes.AllowHostExec {
			batchHostExec = true
			break
		}
	}
	_, artifactsDir, _ := m.SessionArtifactPaths(ctx, sess)
	bundle, err := OpenSessionJailBundleForArtifacts(
		sess.WorkspacePath,
		sess.ID,
		artifactsDir,
		filepath.Join(m.dataDir, "scratch", sess.ID, "work"),
		m.dataDir,
		settings,
		sess.ParamsJSON,
		batchHostExec,
	)
	if err != nil {
		return m.failParallelBatchJail(ctx, run, sess.ID, slots, err, maxConsecErrors, consecToolErrors)
	}
	jail := bundle.Jail
	defer func() { _ = jail.Close() }()

	if sess.WorkspacePath != "" {
		wsLock := m.workspaceLock(sess.WorkspacePath)
		wsLock.RLock()
		defer wsLock.RUnlock()
	}

	batchExec, hasBatchExec := m.tools.(batchToolExecutor)
	m.runParallelWorkers(ctx, run, sess, bundle, userGoal, maxSteps, budget, slots, batchExec, hasBatchExec)

	if ctx.Err() == nil && hasBatchExec {
		finalizeParallelRawSlots(ctx, batchExec, userGoal, slots)
	}

	shouldPause := false
	for k := range slots {
		s := &slots[k]
		if !s.created {
			if updateToolErrorStreak(run, true, maxConsecErrors, consecToolErrors) {
				shouldPause = true
			}
			continue
		}
		isErr := m.applyToolExecutionResult(ctx, run, sess, s.toolRun, s.item.tc, s.budgeted, s.execErr)
		if ctx.Err() != nil {
			return false, true
		}
		if updateToolErrorStreak(run, isErr, maxConsecErrors, consecToolErrors) {
			shouldPause = true
		}
	}
	if ctx.Err() != nil {
		return false, true
	}
	return shouldPause, false
}

func (m *Manager) createParallelToolSlots(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	assistantMsgID string,
	items []preparedToolCall,
) []parallelItemSlot {
	slots := make([]parallelItemSlot, len(items))
	for i, it := range items {
		slots[i].item = it
		m.emitPolicyEvalWarnings(sess.ID, it.tc.Function.Name, it.evalReq, it.evalRes)

		toolRun := buildInitialToolRun(sess.ID, assistantMsgID, it.tc, it.tool, it.evalRes)
		created, err := m.store.CreateToolRun(ctx, toolRun)
		if err != nil {
			errText := fmt.Sprintf("failed to record tool run: %v", err)
			m.appendToolResultMessage(ctx, sess.ID, it.tc.ID, it.tc.Function.Name, "", "", errText, true)
			slots[i].skipFinal = true
			continue
		}
		startedAt := m.nowFn().UTC()
		created.Status = store.ToolRunRunning
		created.StartedAt = &startedAt
		_ = m.store.UpdateToolRun(ctx, created)
		run.addActiveTool(created.ID)
		m.emitToolEvent(sess.ID, run.turnID, "tool.started", created)
		slots[i].toolRun = created
		slots[i].created = true
	}
	return slots
}

func (m *Manager) failParallelBatchJail(
	ctx context.Context,
	run *activeRun,
	sessionID string,
	slots []parallelItemSlot,
	jailErr error,
	maxConsecErrors int,
	consecToolErrors *int,
) (paused, stopped bool) {
	shouldPause := false
	for i := range slots {
		s := &slots[i]
		if !s.created {
			if updateToolErrorStreak(run, true, maxConsecErrors, consecToolErrors) {
				shouldPause = true
			}
			continue
		}
		run.removeActiveTool(s.toolRun.ID)
		isErr := m.finalizeToolError(ctx, run, sessionID, s.toolRun, s.item.tc, "WORKSPACE_ERROR", jailErr.Error())
		if updateToolErrorStreak(run, isErr, maxConsecErrors, consecToolErrors) {
			shouldPause = true
		}
	}
	if ctx.Err() != nil {
		return false, true
	}
	return shouldPause, false
}

func (m *Manager) runParallelWorkers(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	bundle SessionJailBundle,
	userGoal string,
	maxSteps, budget int,
	slots []parallelItemSlot,
	batchExec batchToolExecutor,
	hasBatchExec bool,
) {
	settings := m.settings.Get()
	sem := make(chan struct{}, maxParallelToolCalls)
	var wg sync.WaitGroup

	for i := range slots {
		s := &slots[i]
		if !s.created {
			continue
		}
		wg.Add(1)
		go func(slot *parallelItemSlot) {
			defer wg.Done()
			defer run.removeActiveTool(slot.toolRun.ID)

			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				slot.execErr = ctx.Err()
				slot.skipFinal = true
				return
			}

			throttler := newOutputThrottler(m.hub, sess.ID, run.turnID, slot.toolRun.ID, m.nowFn)
			allowHost := slot.item.evalRes.AllowHostExec
			fullAccessEnv := allowHost && slot.item.evalRes.FullAccessHostEnv
			env := m.buildToolExecEnv(run, sess, slot.toolRun, bundle, settings, userGoal, maxSteps, budget, allowHost, fullAccessEnv, throttler)
			if hasBatchExec {
				slot.rawOut, slot.execErr = batchExec.ExecuteRaw(ctx, env, slot.item.tc.Function.Name, json.RawMessage(slot.item.tc.Function.Arguments))
			} else {
				slot.budgeted, slot.execErr = m.tools.Execute(ctx, env, slot.item.tc.Function.Name, json.RawMessage(slot.item.tc.Function.Arguments))
			}
			throttler.Flush()
		}(s)
	}
	wg.Wait()
}

func finalizeParallelRawSlots(ctx context.Context, batchExec batchToolExecutor, userGoal string, slots []parallelItemSlot) {
	rawIdx := make([]int, 0, len(slots))
	rawItems := make([]tools.RawExecutionItem, 0, len(slots))
	for i := range slots {
		if !slots[i].created || slots[i].skipFinal {
			continue
		}
		rawIdx = append(rawIdx, i)
		rawItems = append(rawItems, tools.RawExecutionItem{
			ToolName: slots[i].item.tc.Function.Name,
			Output:   slots[i].rawOut,
		})
	}
	if len(rawItems) == 0 {
		return
	}
	budgeted, err := batchExec.FinalizeBatchOutputs(ctx, userGoal, rawItems)
	for k, slotIdx := range rawIdx {
		applyFinalizedSlot(&slots[slotIdx], budgeted, k, err)
	}
}

func applyFinalizedSlot(slot *parallelItemSlot, budgeted []tools.BudgetedOutput, k int, err error) {
	if k < len(budgeted) {
		slot.budgeted = budgeted[k]
	}
	if err == nil || slot.execErr != nil {
		return
	}
	if k >= len(budgeted) || (slot.budgeted.OutputBytes == 0 && len(slot.rawOut.Raw) > 0) {
		slot.execErr = err
	}
}
