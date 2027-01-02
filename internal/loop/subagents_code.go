package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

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
	evalRes, evalErr := c.evaluateCodeNodePolicy(ctx, parentRun, parentSess, node, execDir, readOnly)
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
	return c.runCodeNodeShell(ctx, parentRun, parentSess, node, run, execDir, readOnly)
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
	if mode == config.ModeFullAccess {
		mode = config.ModeSandboxAuto
	}
	if mode == "" {
		mode = config.ModeSandboxAuto
	}

	argsJSON, _ := json.Marshal(map[string]any{
		"command":         node.spec.Command,
		"timeout_seconds": codeNodeTimeoutSec(node.spec),
	})
	allowPatterns, allowSubcommands := splitToolAllowRules(parentRun, "run_shell", node.grants)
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
	bundle, err := OpenSessionJailBundleForArtifacts(
		execDir,
		run.ID,
		"",
		filepath.Join(c.mgr.dataDir, "scratch", run.ID, "work"),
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

	redactor := vault.NewSessionRedactor()
	defer redactor.Clear()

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
		AgentDataDir:           c.mgr.dataDir,
		RealHomeDir:            c.mgr.realHomeDir,
		Jail:                   bundle.Jail,
		ExecutionScope:         config.ScopeSandbox,
		EnvAllowlist:           settings.Locked.ShellEnvAllowlist,
		SandboxExtraReadPaths:  settings.Locked.SandboxExtraReadPaths,
		SandboxExtraWritePaths: settings.Locked.SandboxExtraWritePaths,
		AllowHostExec:          false,
		FullAccessHostEnv:      false,
		ReadOnlyWorkspace:      readOnly,
		ToolTimeout:            timeout,
	}
	if parentRun != nil && parentRun.onActivity != nil {
		env.OnOutput = func(_ string, _ []byte) { parentRun.onActivity() }
	}

	budgeted, execErr := c.mgr.tools.Execute(cmdCtx, env, "run_shell", argsJSON)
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
	rawOut = redactor.RedactString(rawOut)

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
	if execErr != nil && exitCode == nil {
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

type groupTokenBudget struct {
	capIn   int64
	capOut  int64
	usedIn  atomic.Int64
	usedOut atomic.Int64
}

func newGroupTokenBudget(parent *activeRun) *groupTokenBudget {
	if parent == nil || (parent.tokenCapIn <= 0 && parent.tokenCapOut <= 0) {
		return nil
	}
	var capIn, capOut int64
	if parent.tokenCapIn > 0 {
		capIn = max(0, int64(parent.tokenCapIn)-parent.tokenUsedIn.Load())
	}
	if parent.tokenCapOut > 0 {
		capOut = max(0, int64(parent.tokenCapOut)-parent.tokenUsedOut.Load())
	}
	return &groupTokenBudget{capIn: capIn, capOut: capOut}
}

func (b *groupTokenBudget) charge(inDelta, outDelta int64) (string, string) {
	if b == nil {
		return "", ""
	}
	inUsed := b.usedIn.Add(inDelta)
	outUsed := b.usedOut.Add(outDelta)
	if b.capIn > 0 && inUsed > b.capIn {
		return "TOKEN_BUDGET_EXCEEDED", fmt.Sprintf("graph used %d input tokens, exceeding remaining cap %d", inUsed, b.capIn)
	}
	if b.capOut > 0 && outUsed > b.capOut {
		return "TOKEN_BUDGET_EXCEEDED", fmt.Sprintf("graph used %d output tokens, exceeding remaining cap %d", outUsed, b.capOut)
	}
	return "", ""
}

type defectEntry struct {
	NodeKey      string                  `json:"node_key"`
	Role         string                  `json:"role"`
	FailureClass store.AgentFailureClass `json:"failure_class"`
	Summary      string                  `json:"summary"`
}

type defectPacket struct {
	Attempt     int           `json:"attempt"`
	MaxAttempts int           `json:"max_attempts"`
	TargetNode  string        `json:"target_node"`
	Defects     []defectEntry `json:"defects"`
}

func buildDefectEntry(run store.AgentRun) defectEntry {
	summary := ""
	if run.ErrorText != nil {
		summary = *run.ErrorText
	} else if run.OutputSummary != nil {
		summary = *run.OutputSummary
	}
	return defectEntry{
		NodeKey:      run.NodeKey,
		Role:         string(run.Role),
		FailureClass: run.FailureClass,
		Summary:      truncateUTF8Bytes(summary, 1024),
	}
}

func formatDefectPacket(targetKey string, attempt, maxAttempts int, defects []defectEntry) string {
	raw, _ := json.Marshal(defectPacket{
		Attempt:     attempt,
		MaxAttempts: maxAttempts,
		TargetNode:  targetKey,
		Defects:     defects,
	})
	body := truncateUTF8Bytes(string(raw), maxDefectPacketBytes)
	return "Correction pass requested by downstream check gate(s). Fix ONLY the defects below inside your current workspace and verify.\n\n[DefectPacket]\n" + body
}
