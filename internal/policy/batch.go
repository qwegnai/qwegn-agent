package policy

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
)

const maxPolicyGuardConcurrency = 4

// BatchGuardClient is optionally implemented by GuardClient backends supporting batched guard screening.
type BatchGuardClient interface {
	GuardBatch(ctx context.Context, reqs []engine.GuardRequest) ([]engine.GuardResponse, error)
}

type pendingShellEval struct {
	index           int
	req             EvalRequest
	mode            config.ApprovalMode
	realHome        string
	parsed          ParsedShell
	explicitAsk     string
	wantsHost       bool
	diskBlocked     bool
	rail            float64
	concurrencySafe bool
}

type pendingExtMCPEval struct {
	index int
	req   EvalRequest
	mode  config.ApprovalMode
}

type pendingReadOnlyEval struct {
	index int
	req   EvalRequest
}

type batchEvalState struct {
	settings        config.Settings
	results         []EvalResult
	shellPending    []pendingShellEval
	extMCPPending   []pendingExtMCPEval
	readOnlyPending []pendingReadOnlyEval
}

// EvaluateBatch authorizes multiple tool invocations, probing Decision Model readiness once
// and batch-screening any run_shell calls that require qwg_guard.
func (e *Evaluator) EvaluateBatch(ctx context.Context, reqs []EvalRequest) ([]EvalResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(reqs) == 0 {
		return nil, nil
	}
	if len(reqs) == 1 {
		res, err := e.Evaluate(ctx, reqs[0])
		if err != nil {
			return nil, err
		}
		return []EvalResult{res}, nil
	}

	state := &batchEvalState{
		settings: e.settings.Get(),
		results:  make([]EvalResult, len(reqs)),
	}
	clampedReqs := make([]EvalRequest, len(reqs))
	for i, req := range reqs {
		mode := e.resolveEffectiveMode(state.settings, req.Mode)
		req, mode = clampUnattendedRequest(req, mode)
		req.Mode = mode
		clampedReqs[i] = req
		if err := e.classifyBatchItem(ctx, state, i, req); err != nil {
			return nil, err
		}
	}

	decisionChecked := false
	decisionLoaded := false
	if e.decisionStatus != nil && (len(state.extMCPPending) > 0 || len(state.shellPending) > 0 || len(state.readOnlyPending) > 0) {
		decisionChecked = true
		decisionLoaded = e.isDecisionLoaded(ctx)
	}

	if err := e.resolvePendingReadOnly(ctx, state, decisionChecked, decisionLoaded); err != nil {
		return nil, err
	}
	resolvePendingExtMCP(e, ctx, state, decisionChecked, decisionLoaded)
	e.resolvePendingShells(ctx, state, decisionChecked, decisionLoaded)
	for i := range state.results {
		state.results[i] = finalizeUnattendedDecision(clampedReqs[i], state.results[i])
	}
	return state.results, nil
}

func (e *Evaluator) resolveEffectiveMode(settings config.Settings, mode config.ApprovalMode) config.ApprovalMode {
	if !mode.Valid() {
		mode = settings.Ergonomic.DefaultApprovalMode
	}
	if mode == config.ModeAuto && !settings.Locked.AllowAutoMode {
		return config.ModeAsk
	}
	if mode == config.ModeFullAccess && !settings.Locked.AllowFullAccess {
		return config.ModeAsk
	}
	return mode
}

func (e *Evaluator) classifyBatchItem(ctx context.Context, state *batchEvalState, idx int, req EvalRequest) error {
	mode := e.resolveEffectiveMode(state.settings, req.Mode)
	// Mirror Evaluate: screen Host Mode file targets before the read-only-tool fast path.
	if mode != config.ModeReadOnly {
		if res, handled := e.screenExternalFileTool(ctx, state.settings, req); handled {
			state.results[idx] = res
			return nil
		}
	}
	if res, handled := evaluatePreModeReadOnly(mode, state.settings, req); handled {
		state.results[idx] = res
		return nil
	}
	if mode == config.ModeReadOnly {
		state.readOnlyPending = append(state.readOnlyPending, pendingReadOnlyEval{
			index: idx,
			req:   req,
		})
		return nil
	}

	if handled, err := e.classifyBatchVaultTool(ctx, state, idx, mode, req); handled || err != nil {
		return err
	}
	switch req.ToolName {
	case "edit_file":
		state.results[idx] = e.evaluateEditFile(mode, state.settings, req)
	case "download_file":
		state.results[idx] = evaluateDownloadFile(mode, state.settings, req)
	case "qwg_vault_mount":
		state.results[idx] = e.evaluateVaultMount(mode, state.settings, req)
	case "run_shell":
		return e.classifyBatchShell(state, idx, mode, req)
	default:
		classifyBatchOther(state, idx, mode, req)
	}
	return nil
}

func (e *Evaluator) classifyBatchVaultTool(ctx context.Context, state *batchEvalState, idx int, mode config.ApprovalMode, req EvalRequest) (bool, error) {
	switch req.ToolName {
	case "request_secret":
		state.results[idx] = evaluateRequestSecret(req)
		return true, nil
	case "vault_http":
		state.results[idx] = evaluateVaultHTTP(mode, state.settings, req)
		return true, nil
	case "vault_totp":
		state.results[idx] = evaluateVaultTOTP(state.settings, req)
		return true, nil
	case "run_shell_with_secrets":
		res, err := e.evaluateRunShellWithSecrets(ctx, mode, state.settings, req)
		if err != nil {
			return true, err
		}
		state.results[idx] = res
		return true, nil
	default:
		return false, nil
	}
}

func classifyBatchOther(state *batchEvalState, idx int, mode config.ApprovalMode, req EvalRequest) {
	if res, handled := evaluateOtherToolStatic(state.settings, req); handled {
		state.results[idx] = res
		return
	}
	if isExternalMCPTool(req.ToolName) {
		state.extMCPPending = append(state.extMCPPending, pendingExtMCPEval{
			index: idx,
			req:   req,
			mode:  mode,
		})
		return
	}
	state.results[idx] = finishOtherMutatingTool(mode, req)
}

func (e *Evaluator) classifyBatchShell(state *batchEvalState, idx int, mode config.ApprovalMode, req EvalRequest) error {
	if strings.TrimSpace(req.Command) == "" {
		state.results[idx] = EvalResult{
			Decision:     DecisionDeny,
			Reason:       "empty shell command",
			ErrorCode:    "POLICY_DENIED",
			GuardVerdict: "deny",
		}
		return nil
	}
	realHome := req.RealHomeDir
	if realHome == "" {
		realHome, _ = os.UserHomeDir()
	}

	parsed, err := ParseShellCommandWithHome(req.Command, realHome)
	if err != nil {
		return err
	}
	if denied, ok := checkShellStaticDenies(state.settings.Locked.ToolRules.Deny, req.Command, parsed); ok {
		state.results[idx] = denied
		return nil
	}

	concurrencySafe := parsed.Simple && IsReadOnlyShellCommand(parsed)
	fullAccess := mode == config.ModeFullAccess
	wantsHost := fullAccess || hostScopeRequested(req, state.settings)
	diskBlocked := wantsHost && !state.settings.Locked.AllowUnsandboxedExec
	explicitAsk := matchShellRuleSet(state.settings.Locked.ToolRules.Ask, req.Command, parsed)
	// Mirror Evaluate: Full Access resolves without the guard batch, and allow
	// rules inside Seatbelt plus Host Mode session rules / AST-proven read-only
	// commands skip it entirely.
	if res, ok := fullAccessShellDecision(req, parsed, fullAccess, diskBlocked, explicitAsk); ok {
		res.ConcurrencySafe = concurrencySafe
		attachApprovalScopes(&res, parsed)
		state.results[idx] = res
		return nil
	}
	if allowed, ok := fastShellAllow(mode, state.settings, req, parsed, wantsHost, diskBlocked, explicitAsk, realHome); ok {
		allowed.ConcurrencySafe = concurrencySafe
		state.results[idx] = allowed
		return nil
	}

	state.shellPending = append(state.shellPending, pendingShellEval{
		index:           idx,
		req:             req,
		mode:            mode,
		realHome:        realHome,
		parsed:          parsed,
		explicitAsk:     explicitAsk,
		wantsHost:       wantsHost,
		diskBlocked:     diskBlocked,
		rail:            e.effectiveHostRail(wantsHost, diskBlocked),
		concurrencySafe: concurrencySafe,
	})
	return nil
}

func (e *Evaluator) resolvePendingReadOnly(ctx context.Context, state *batchEvalState, decisionChecked, decisionLoaded bool) error {
	for _, p := range state.readOnlyPending {
		res, err := e.evaluateReadOnlyMode(ctx, state.settings, p.req, decisionChecked, decisionLoaded)
		if err != nil {
			return err
		}
		state.results[p.index] = res
	}
	return nil
}

func resolvePendingExtMCP(e *Evaluator, ctx context.Context, state *batchEvalState, decisionChecked, decisionLoaded bool) {
	for _, p := range state.extMCPPending {
		if p.req.Unattended && p.req.Mutating {
			state.results[p.index] = evaluateUnattendedExternalMCP(p.req)
			continue
		}
		if decisionChecked && !decisionLoaded {
			state.results[p.index] = externalMCPDecisionUnloadedResult(p.req.ToolName)
			continue
		}
		if res, handled := e.screenExternalMCPCall(ctx, p.req); handled {
			state.results[p.index] = res
			continue
		}
		state.results[p.index] = finishOtherMutatingTool(p.mode, p.req)
	}
}

func (e *Evaluator) resolvePendingShells(ctx context.Context, state *batchEvalState, decisionChecked, decisionLoaded bool) {
	pending := state.shellPending
	if len(pending) == 0 {
		return
	}

	if decisionChecked && !decisionLoaded {
		for _, p := range pending {
			state.results[p.index] = e.finalizeUnloadedShell(p)
		}
		return
	}
	if e.guard == nil {
		for _, p := range pending {
			guardRes := EvalResult{
				GuardVerdict:  "confirm",
				GuardReason:   "guard client not configured; fail-closed confirm",
				GuardDegraded: true,
			}
			state.results[p.index] = e.finalizePendingShell(p, guardRes)
		}
		return
	}

	guardReqs := make([]engine.GuardRequest, len(pending))
	for i, p := range pending {
		guardReqs[i] = engine.GuardRequest{
			Command:       p.req.Command,
			ActingRail:    p.rail,
			ExtraRedLines: DefaultExtraRedLines(p.realHome),
		}
	}
	guardResults := e.callGuardBatch(ctx, guardReqs)
	for i, p := range pending {
		state.results[p.index] = e.finalizePendingShell(p, guardResults[i])
	}
}

func (e *Evaluator) finalizeUnloadedShell(p pendingShellEval) EvalResult {
	if hit := MatchExtraRedLine(p.req.Command, p.realHome); hit != "" {
		return EvalResult{
			Decision:          DecisionDeny,
			Reason:            fmt.Sprintf("shell command blocked by hard red-line: %s", hit),
			ErrorCode:         "GUARD_DENIED",
			CanApproveSession: false,
			GuardVerdict:      "deny",
			GuardReason:       hit,
			GuardRedLine:      true,
		}
	}
	guardRes := EvalResult{
		GuardVerdict:  "confirm",
		GuardReason:   "decision model not loaded; failing closed to local policy",
		GuardDegraded: true,
	}
	return e.finalizePendingShell(p, guardRes)
}

func (e *Evaluator) finalizePendingShell(p pendingShellEval, guardRes EvalResult) EvalResult {
	allowReadOnlyParts := e.settings.Get().Ergonomic.AskAutoAllowReadOnly && !CommandReferencesSensitivePath(p.req.Command, p.realHome)
	res := e.finalizeShellDecision(p.mode, p.req.Autopilot, p.wantsHost, p.explicitAsk, p.req.Command, p.parsed, p.req.SessionAllowRules, p.req.SessionAllowSubcommands, allowReadOnlyParts, guardRes, p.rail)
	if res.Decision != DecisionDeny {
		applySandboxGateToResult(&res, p.wantsHost, p.diskBlocked, p.rail)
		markFullAccessHostEnv(&res, p.mode == config.ModeFullAccess, p.diskBlocked)
	}
	res.ConcurrencySafe = p.concurrencySafe
	attachApprovalScopes(&res, p.parsed)
	return res
}

func (e *Evaluator) callGuardBatch(ctx context.Context, reqs []engine.GuardRequest) []EvalResult {
	if bg, ok := e.guard.(BatchGuardClient); ok {
		resps, err := bg.GuardBatch(ctx, reqs)
		if err == nil && len(resps) == len(reqs) {
			out := make([]EvalResult, len(resps))
			for i, r := range resps {
				out[i] = guardResponseToEvalResult(r)
			}
			return out
		}
		if err != nil {
			out := make([]EvalResult, len(reqs))
			for i := range reqs {
				out[i] = EvalResult{
					GuardVerdict:  "confirm",
					GuardReason:   fmt.Sprintf("qwg_guard unavailable (%v); fail-closed confirm", err),
					GuardDegraded: true,
				}
			}
			return out
		}
	}

	return e.fanOutSingleGuard(ctx, reqs)
}

func (e *Evaluator) fanOutSingleGuard(ctx context.Context, reqs []engine.GuardRequest) []EvalResult {
	out := make([]EvalResult, len(reqs))
	sem := make(chan struct{}, maxPolicyGuardConcurrency)
	var wg sync.WaitGroup

	for i, req := range reqs {
		wg.Add(1)
		go func(idx int, r engine.GuardRequest) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				out[idx] = EvalResult{
					GuardVerdict:  "confirm",
					GuardReason:   fmt.Sprintf("qwg_guard cancelled (%v); fail-closed confirm", ctx.Err()),
					GuardDegraded: true,
				}
				return
			}
			resp, err := e.guard.Guard(ctx, r)
			if err != nil {
				out[idx] = EvalResult{
					GuardVerdict:  "confirm",
					GuardReason:   fmt.Sprintf("qwg_guard unavailable (%v); fail-closed confirm", err),
					GuardDegraded: true,
				}
				return
			}
			out[idx] = guardResponseToEvalResult(resp)
		}(i, req)
	}
	wg.Wait()
	return out
}
