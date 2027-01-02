package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/policy"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
	"github.com/qwegnai/qwegn-agent/internal/vault"
)

const codeNodeParamsJSON = `{"execution_scope":"sandbox"}`

type codeNodeOutputPayload struct {
	Command      string                  `json:"command"`
	ReadOnly     bool                    `json:"read_only"`
	ExitCode     *int                    `json:"exit_code,omitempty"`
	ErrorCode    string                  `json:"error_code,omitempty"`
	FailureClass store.AgentFailureClass `json:"failure_class,omitempty"`
	Output       string                  `json:"output"`
}

func (c *subagentCoordinator) executeCodeNode(
	ctx context.Context,
	parentRun *activeRun,
	parentSess store.Session,
	node *dagNode,
	execDir string,
) store.AgentRun {
	sem := c.nodeSem(node.unattended)
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-ctx.Done():
		return c.markCancelledRun(parentSess.ID, node.run)
	}

	childCtx, childCancel := context.WithCancel(ctx)
	execRec := c.registerActiveExec(node.run, childCancel)
	defer c.unregisterActiveExec(execRec)

	now := c.mgr.nowFn().UTC()
	run := node.run
	run.StartedAt = &now
	run.Status = store.AgentRunRunning
	run.FailureClass = store.FailureClassNone
	run.ErrorText = nil
	_ = c.mgr.store.UpdateAgentRun(context.Background(), run)
	c.mgr.emitSubagentProgress(parentSess.ID, run.ID, 1, 1)

	if strings.TrimSpace(execDir) == "" {
		return c.finalizeCodeNodeError(parentSess.ID, run, store.FailureClassBlockedEnv, "code node requires a valid workspace or upstream worktree")
	}

	readOnly := node.spec.IsReadOnlyCode()
	evalRes, evalErr := c.evaluateCodeNodePolicy(childCtx, parentRun, parentSess, node, execDir, readOnly)
	if errors.Is(childCtx.Err(), context.Canceled) {
		return c.markCancelledRun(parentSess.ID, run)
	}
	if evalErr != nil {
		return c.finalizeCodeNodeError(parentSess.ID, run, store.FailureClassBlockedPolicy, evalErr.Error())
	}
	if evalRes.Decision == policy.DecisionDeny || evalRes.Decision == policy.DecisionAsk {
		reason := strings.TrimSpace(evalRes.Reason)
		if reason == "" {
			reason = "code node command denied by policy"
		}
		if evalRes.Decision == policy.DecisionAsk {
			reason = "code node failed closed on approval-required command: " + reason
		}
		return c.finalizeCodeNodeError(parentSess.ID, run, store.FailureClassBlockedPolicy, reason)
	}

	if !readOnly {
		wsLock := c.mgr.workspaceLock(execDir)
		wsLock.Lock()
		defer wsLock.Unlock()
	}
	return c.runCodeNodeShell(childCtx, parentRun, parentSess, node, run, execDir, readOnly)
}

func (c *subagentCoordinator) evaluateCodeNodePolicy(
	ctx context.Context,
	parentRun *activeRun,
	parentSess store.Session,
	node *dagNode,
	execDir string,
	readOnly bool,
) (policy.EvalResult, error) {
	if c.mgr.policy == nil {
		return policy.EvalResult{Decision: policy.DecisionDeny, Reason: "policy evaluator unavailable"}, nil
	}
	mode := parentSess.ApprovalMode
	if mode == config.ModeFullAccess || mode == "" {
		mode = config.ModeSandboxAuto
	}

	argsJSON, _ := json.Marshal(map[string]any{
		"command":         node.spec.Command,
		"timeout_seconds": codeNodeTimeoutSec(node.spec),
	})
	rules := c.mgr.loadEffectiveAllowRules(ctx, parentRun, parentSess)
	allowPatterns, allowSubcommands := splitToolAllowRules(parentRun, "run_shell", rules)
	req := policy.EvalRequest{
		SessionID:               parentSess.ID,
		Mode:                    mode,
		ExecutionScope:          config.ScopeSandbox,
		UserGoal:                node.spec.Goal,
		WorkspaceRoot:           execDir,
		RealHomeDir:             c.mgr.realHomeDir,
		ToolName:                "run_shell",
		Mutating:                !readOnly,
		ArgsJSON:                string(argsJSON),
		Command:                 node.spec.Command,
		Autopilot:               node.autopilot,
		Unattended:              node.unattended,
		PlanMode:                mode == config.ModeReadOnly,
		SessionAllowRules:       allowPatterns,
		SessionAllowSubcommands: allowSubcommands,
	}
	return c.mgr.policy.Evaluate(ctx, req)
}

func (c *subagentCoordinator) runCodeNodeShell(
	ctx context.Context,
	parentRun *activeRun,
	parentSess store.Session,
	node *dagNode,
	run store.AgentRun,
	execDir string,
	readOnly bool,
) store.AgentRun {
	if c.mgr.tools == nil {
		return c.finalizeCodeNodeError(parentSess.ID, run, store.FailureClassBlockedEnv, "tool registry unavailable")
	}
	settings := c.mgr.settings.Get()
	scratchWorkDir := filepath.Join(c.mgr.dataDir, "scratch", run.ID, "work")
	extraWrites := settings.Locked.SandboxExtraWritePaths
	if readOnly {
		scratchWorkDir = ""
		extraWrites = nil
	}
	bundle, err := OpenSessionJailBundleForArtifacts(
		execDir,
		run.ID,
		"",
		scratchWorkDir,
		c.mgr.dataDir,
		settings,
		codeNodeParamsJSON,
		false,
	)
	if err != nil {
		return c.finalizeCodeNodeError(parentSess.ID, run, store.FailureClassBlockedEnv, err.Error())
	}
	defer func() {
		_ = bundle.Jail.Close()
		_ = os.RemoveAll(filepath.Join(c.mgr.dataDir, "scratch", run.ID))
	}()

	var redactor *vault.SessionRedactor
	if parentRun != nil {
		redactor = parentRun.redactor
	}

	timeoutSec := codeNodeTimeoutSec(node.spec)
	timeout := time.Duration(timeoutSec) * time.Second
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	argsJSON, _ := json.Marshal(map[string]any{
		"command":         node.spec.Command,
		"timeout_seconds": timeoutSec,
	})
	env := tools.ExecEnv{
		SessionID:              parentSess.ID,
		RequestID:              "code_" + store.NewID(),
		UserGoal:               node.spec.Goal,
		WorkspaceRoot:          execDir,
		AgentDataDir:           c.mgr.agentDataDir,
		RealHomeDir:            c.mgr.realHomeDir,
		Jail:                   bundle.Jail,
		ExecutionScope:         config.ScopeSandbox,
		EnvAllowlist:           settings.Locked.ShellEnvAllowlist,
		EnvVars:                settings.Ergonomic.ShellEnvVars,
		SandboxExtraReadPaths:  settings.Locked.SandboxExtraReadPaths,
		SandboxExtraWritePaths: extraWrites,
		AllowHostExec:          false,
		FullAccessHostEnv:      false,
		ReadOnlyWorkspace:      readOnly,
		ToolTimeout:            timeout,
	}
	var onActivity func()
	if parentRun != nil {
		onActivity = parentRun.onActivity
	}
	streamer := &codeOutputStreamer{
		minInterval: codeLiveEmitInterval,
		redactor:    redactor,
		onActivity:  onActivity,
		emit: func(tail string) {
			c.mgr.emitSubagentCodeOutput(parentSess.ID, run.ID, tail)
		},
	}
	env.OnOutput = streamer.OnOutput

	budgeted, execErr := c.mgr.tools.Execute(cmdCtx, env, "run_shell", argsJSON)
	if errors.Is(ctx.Err(), context.Canceled) {
		return c.markCancelledRun(parentSess.ID, run)
	}
	return c.persistCodeNodeOutcome(parentSess.ID, node, run, readOnly, budgeted, execErr, cmdCtx.Err(), redactor)
}

func (c *subagentCoordinator) persistCodeNodeOutcome(
	parentSessionID string,
	node *dagNode,
	run store.AgentRun,
	readOnly bool,
	budgeted tools.BudgetedOutput,
	execErr error,
	ctxErr error,
	redactor *vault.SessionRedactor,
) store.AgentRun {
	fin := c.mgr.nowFn().UTC()
	run.FinishedAt = &fin
	run.StepsUsed = 1

	rawOut := budgeted.OutputInline
	if rawOut == "" && execErr != nil {
		rawOut = execErr.Error()
	}
	if redactor != nil {
		rawOut = redactor.RedactString(rawOut)
	}

	exitCode := budgeted.ExitCode
	errCode := budgeted.ErrorCode
	if errors.Is(ctxErr, context.DeadlineExceeded) && errCode == "" {
		errCode = "TIMEOUT"
	}

	status, fClass, errMsg := classifyCodeNodeResult(exitCode, errCode, execErr, rawOut)
	run.Status = status
	run.FailureClass = fClass
	if errMsg != "" {
		run.ErrorText = &errMsg
	}

	payload, _ := json.Marshal(codeNodeOutputPayload{
		Command:      node.spec.Command,
		ReadOnly:     readOnly,
		ExitCode:     exitCode,
		ErrorCode:    errCode,
		FailureClass: fClass,
		Output:       rawOut,
	})
	if budgeted.OutputBlobID != "" {
		id := budgeted.OutputBlobID
		run.OutputBlobID = &id
	} else if len(payload) > maxSubagentSummaryBytes && c.mgr.store != nil {
		if b, bErr := c.mgr.store.PutBlob(context.Background(), store.BlobPurposeToolOutput, "application/json", "code_node.json", payload); bErr == nil {
			run.OutputBlobID = &b.SHA256
		}
	}
	summary := truncateUTF8Bytes(string(payload), maxSubagentSummaryBytes)
	run.OutputSummary = &summary

	_ = c.mgr.store.UpdateAgentRun(context.Background(), run)
	c.emitSubagentCompleted(parentSessionID, run)
	return run
}

func isCodeEnvFailure(exitCode *int, errCode string, execErr error) (string, bool) {
	if errors.Is(execErr, sandbox.ErrTimeout) || errCode == "TIMEOUT" || errCode == "SEATBELT_DENIED" {
		return fmt.Sprintf("code node environment error (%s)", errCode), true
	}
	if exitCode != nil && (*exitCode == 126 || *exitCode == 127) {
		return fmt.Sprintf("code node exec failed (exit %d)", *exitCode), true
	}
	if execErr != nil {
		return execErr.Error(), true
	}
	return "", false
}

func classifyCodeNodeResult(exitCode *int, errCode string, execErr error, rawOut string) (store.AgentRunStatus, store.AgentFailureClass, string) {
	if execErr == nil && errCode == "" && (exitCode == nil || *exitCode == 0) {
		return store.AgentRunSucceeded, store.FailureClassNone, ""
	}
	if prefix, ok := isCodeEnvFailure(exitCode, errCode, execErr); ok {
		return store.AgentRunFailed, store.FailureClassBlockedEnv, truncateUTF8Bytes(prefix+": "+rawOut, 400)
	}
	codeVal := -1
	if exitCode != nil {
		codeVal = *exitCode
	}
	return store.AgentRunFailed, store.FailureClassVerification, fmt.Sprintf("code node exited %d: %s", codeVal, truncateUTF8Bytes(rawOut, 400))
}

func (c *subagentCoordinator) finalizeCodeNodeError(parentSessionID string, run store.AgentRun, fClass store.AgentFailureClass, errMsg string) store.AgentRun {
	fin := c.mgr.nowFn().UTC()
	run.Status = store.AgentRunFailed
	run.FailureClass = fClass
	run.ErrorText = &errMsg
	run.FinishedAt = &fin
	_ = c.mgr.store.UpdateAgentRun(context.Background(), run)
	c.emitSubagentCompleted(parentSessionID, run)
	return run
}

func codeNodeTimeoutSec(spec tools.DelegateTaskSpec) int {
	if spec.TimeoutSec > 0 && spec.TimeoutSec <= store.MaxCodeNodeTimeoutSec {
		return spec.TimeoutSec
	}
	return store.DefaultCodeNodeTimeoutSec
}

// groupTokenBudget charges concurrent subagent token deltas directly onto parentRun's
// atomic counters so exhausted (0 remaining) and sequential batches cannot overspend.
type groupTokenBudget struct {
	parent    *activeRun
	hasCapIn  bool
	hasCapOut bool
	capIn     int64
	capOut    int64
}

func newGroupTokenBudget(parent *activeRun) *groupTokenBudget {
	if parent == nil || (parent.tokenCapIn <= 0 && parent.tokenCapOut <= 0) {
		return nil
	}
	return &groupTokenBudget{
		parent:    parent,
		hasCapIn:  parent.tokenCapIn > 0,
		hasCapOut: parent.tokenCapOut > 0,
		capIn:     int64(parent.tokenCapIn),
		capOut:    int64(parent.tokenCapOut),
	}
}

func (b *groupTokenBudget) charge(inDelta, outDelta int64) (string, string) {
	if b == nil || b.parent == nil {
		return "", ""
	}
	inUsed := b.parent.tokenUsedIn.Add(inDelta)
	outUsed := b.parent.tokenUsedOut.Add(outDelta)
	if b.hasCapIn && inUsed > b.capIn {
		return "TOKEN_BUDGET_EXCEEDED", fmt.Sprintf("graph used %d input tokens, exceeding cap %d", inUsed, b.capIn)
	}
	if b.hasCapOut && outUsed > b.capOut {
		return "TOKEN_BUDGET_EXCEEDED", fmt.Sprintf("graph used %d output tokens, exceeding cap %d", outUsed, b.capOut)
	}
	return "", ""
}

type defectEntry struct {
	NodeKey      string                  `json:"node_key"`
	Role         string                  `json:"role"`
	FailureClass store.AgentFailureClass `json:"failure_class"`
	Summary      string                  `json:"summary"`
	StderrTail   string                  `json:"stderr_tail,omitempty"`
}

type defectPacket struct {
	Attempt     int           `json:"attempt"`
	MaxAttempts int           `json:"max_attempts"`
	TargetNode  string        `json:"target_node"`
	Defects     []defectEntry `json:"defects"`
}

func buildDefectEntry(run store.AgentRun) defectEntry {
	summary := ""
	stderrTail := ""
	if run.ErrorText != nil {
		summary = *run.ErrorText
	}
	if run.OutputSummary != nil && *run.OutputSummary != "" {
		if run.Role == store.AgentRoleCode {
			var payload codeNodeOutputPayload
			if json.Unmarshal([]byte(*run.OutputSummary), &payload) == nil && payload.Output != "" {
				stderrTail = tailUTF8Bytes(payload.Output, 512)
			}
		}
		if summary == "" {
			summary = *run.OutputSummary
		}
	}
	return defectEntry{
		NodeKey:      run.NodeKey,
		Role:         string(run.Role),
		FailureClass: run.FailureClass,
		Summary:      truncateUTF8Bytes(summary, 512),
		StderrTail:   stderrTail,
	}
}

func tailUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && (s[start]&0xC0) == 0x80 {
		start++
	}
	return s[start:]
}

func formatDefectPacket(targetKey string, attempt, maxAttempts int, defects []defectEntry) string {
	trimmed := make([]defectEntry, len(defects))
	copy(trimmed, defects)
	pkt := defectPacket{
		Attempt:     attempt,
		MaxAttempts: maxAttempts,
		TargetNode:  targetKey,
		Defects:     trimmed,
	}
	raw, _ := json.Marshal(pkt)
	for len(raw) > maxDefectPacketBytes && len(pkt.Defects) > 0 {
		for i := range pkt.Defects {
			pkt.Defects[i].StderrTail = truncateUTF8Bytes(pkt.Defects[i].StderrTail, len(pkt.Defects[i].StderrTail)/2)
			pkt.Defects[i].Summary = truncateUTF8Bytes(pkt.Defects[i].Summary, max(len(pkt.Defects[i].Summary)/2, 64))
		}
		raw, _ = json.Marshal(pkt)
		if len(raw) > maxDefectPacketBytes && len(pkt.Defects) > 1 {
			pkt.Defects = pkt.Defects[:len(pkt.Defects)-1]
			raw, _ = json.Marshal(pkt)
		}
	}
	return "Correction pass requested by downstream check gate(s). Fix ONLY the defects below inside your current workspace and verify.\n\n[DefectPacket]\n" + string(raw)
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

func appendAttemptHistory(run *store.AgentRun) {
	if run.Status == store.AgentRunQueued {
		return
	}
	var history []store.AgentRunAttempt
	if run.AttemptsJSON != "" && run.AttemptsJSON != "[]" {
		_ = json.Unmarshal([]byte(run.AttemptsJSON), &history)
	}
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
	history = append(history, entry)
	if enc, err := json.Marshal(history); err == nil {
		run.AttemptsJSON = string(enc)
	}
}

func isDescendantOfPendingRetry(nodeKey string, st *dagExecState) bool {
	for targetKey, defects := range st.pendingDefects {
		if len(defects) == 0 {
			continue
		}
		if collectTransitiveDescendants(targetKey, st.revAdj)[nodeKey] {
			return true
		}
	}
	return false
}

func filterNotInSet(in []string, skip map[string]bool) []string {
	if len(skip) == 0 {
		return in
	}
	out := make([]string, 0, len(in))
	for _, k := range in {
		if !skip[k] {
			out = append(out, k)
		}
	}
	return out
}

func resolveCoalescedMaxAttempts(target *dagNode, defects []defectEntry, onFailCeil map[string]int) int {
	m := max(target.run.MaxAttempts, 1)
	for _, d := range defects {
		if c := onFailCeil[d.NodeKey]; c > 0 && c < m {
			m = c
		}
	}
	return m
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

const (
	maxCodeLiveOutputBytes = 4096
	codeLiveEmitInterval   = 250 * time.Millisecond
)

type codeOutputStreamer struct {
	mu          sync.Mutex
	buf         []byte
	lastEmit    time.Time
	minInterval time.Duration
	redactor    *vault.SessionRedactor
	onActivity  func()
	emit        func(tail string)
}

func (s *codeOutputStreamer) OnOutput(_ string, chunk []byte) {
	if s.onActivity != nil {
		s.onActivity()
	}
	if len(chunk) == 0 || s.emit == nil {
		return
	}
	now := time.Now()
	s.mu.Lock()
	s.buf = append(s.buf, chunk...)
	if len(s.buf) > maxCodeLiveOutputBytes {
		drop := len(s.buf) - maxCodeLiveOutputBytes
		for drop < len(s.buf) && !utf8.RuneStart(s.buf[drop]) {
			drop++
		}
		s.buf = append([]byte(nil), s.buf[drop:]...)
	}
	if !s.lastEmit.IsZero() && now.Sub(s.lastEmit) < s.minInterval {
		s.mu.Unlock()
		return
	}
	snapshot := string(s.buf)
	s.lastEmit = now
	s.mu.Unlock()

	if s.redactor != nil {
		snapshot = s.redactor.RedactString(snapshot)
	}
	s.emit(snapshot)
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
