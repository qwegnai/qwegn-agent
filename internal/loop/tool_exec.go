package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/policy"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
	"github.com/qwegnai/qwegn-agent/internal/vault"
)

func (m *Manager) executeOneToolCall(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	assistantMsgID, userGoal string,
	maxSteps, budget int,
	tc engine.ToolCall,
) bool {
	if !m.enforceSubagentToolAllowlist(ctx, run, sess.ID, tc) {
		return true
	}
	tool, known := m.tools.Get(tc.Function.Name)
	if !known {
		errText := fmt.Sprintf("unknown tool %q", tc.Function.Name)
		m.appendToolResultMessage(ctx, sess.ID, tc.ID, tc.Function.Name, "", "", errText, true)
		m.recordAutopilotToolOutcome(run, tc, nil, "UNKNOWN_TOOL", true, errText)
		return true
	}

	evalReq := m.buildPolicyEvalRequest(ctx, run, sess, tool, tc, userGoal)
	evalRes, err := m.policy.Evaluate(ctx, evalReq)
	toolErrored, _ := m.executePreparedToolCall(ctx, run, sess, assistantMsgID, userGoal, maxSteps, budget, tc, tool, known, evalReq, evalRes, err)
	return toolErrored
}

func (m *Manager) executePreparedToolCall(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	assistantMsgID, userGoal string,
	maxSteps, budget int,
	tc engine.ToolCall,
	tool tools.Tool,
	known bool,
	evalReq policy.EvalRequest,
	evalRes policy.EvalResult,
	evalErr error,
) (toolErrored, triggeredApproval bool) {
	if !known {
		errText := fmt.Sprintf("unknown tool %q", tc.Function.Name)
		m.appendToolResultMessage(ctx, sess.ID, tc.ID, tc.Function.Name, "", "", errText, true)
		m.recordAutopilotToolOutcome(run, tc, nil, "UNKNOWN_TOOL", true, errText)
		return true, false
	}
	if evalErr != nil {
		errText := fmt.Sprintf("policy evaluation failed: %v", evalErr)
		m.appendToolResultMessage(ctx, sess.ID, tc.ID, tc.Function.Name, "", "", errText, true)
		m.recordAutopilotToolOutcome(run, tc, nil, "POLICY_ERROR", true, errText)
		return true, false
	}
	m.emitPolicyEvalWarnings(sess.ID, tc.Function.Name, evalReq, evalRes)

	toolRun := buildInitialToolRun(sess.ID, assistantMsgID, tc, tool, evalRes)
	toolRun, err := m.store.CreateToolRun(ctx, toolRun)
	if err != nil {
		errText := fmt.Sprintf("failed to record tool run: %v", err)
		m.appendToolResultMessage(ctx, sess.ID, tc.ID, tc.Function.Name, "", "", errText, true)
		return true, false
	}

	if evalRes.Decision == policy.DecisionDeny {
		return m.finalizeDeniedToolRun(ctx, run, sess.ID, toolRun, evalRes.ErrorCode, evalRes.Reason), false
	}
	hostApproved := false
	if evalRes.Decision == policy.DecisionAsk {
		if run != nil && run.unattended {
			reason := strings.TrimSpace(evalRes.Reason)
			if reason == "" {
				reason = "unattended automation cannot prompt for interactive approval"
			}
			return m.finalizeDeniedToolRun(ctx, run, sess.ID, toolRun, policy.ErrCodeUnattendedPermissionRequired, reason), false
		}
		triggeredApproval = true
		if ok, cont := m.handlePendingToolApproval(ctx, run, sess, toolRun, evalRes, maxSteps, budget); !ok {
			return cont, triggeredApproval
		}
		hostApproved = evalRes.HostApprovalRequired
	}

	allowHostExec := evalRes.AllowHostExec || (hostApproved && !evalRes.GuardRedLine)
	fullAccessEnv := allowHostExec && evalRes.FullAccessHostEnv
	return m.runAuthorizedTool(ctx, run, sess, tool, toolRun, tc, userGoal, maxSteps, budget, allowHostExec, fullAccessEnv), triggeredApproval
}

func (m *Manager) emitPolicyEvalWarnings(sessID, toolName string, evalReq policy.EvalRequest, evalRes policy.EvalResult) {
	// An interactive approval card already carries the guard verdict, confidence,
	// host/degraded/red-line badges, and risk summary for this tool run, so a
	// policy-eval warning splash would only duplicate the card. Keep warnings
	// for deny and allow outcomes, where no card is shown.
	if evalRes.Decision == policy.DecisionAsk {
		return
	}
	if evalRes.SandboxFallbackCode != "" {
		m.emitWarning(sessID, evalRes.SandboxFallbackCode, evalRes.SandboxFallbackReason, map[string]any{
			"tool_name": toolName,
		})
	} else if evalRes.GuardDegraded && (!evalReq.Autopilot || evalRes.Decision != policy.DecisionAllow) {
		m.emitWarning(sessID, "SIDECAR_DEGRADED", "Decision sidecar degraded; failing closed to interactive confirmation.", map[string]any{
			"tool_name": toolName,
			"reason":    evalRes.GuardReason,
		})
	}
}

func (m *Manager) loadEffectiveAllowRules(ctx context.Context, run *activeRun, sess store.Session) []store.SessionAllowRule {
	rules, _ := m.store.ListSessionAllowRules(ctx, sess.ID)
	if (run != nil && run.unattended) || strings.TrimSpace(sess.WorkspacePath) == "" {
		return rules
	}
	wsRules, err := m.store.ListWorkspaceAllowRules(ctx, sess.WorkspacePath)
	if err != nil || len(wsRules) == 0 {
		return rules
	}
	merged := make([]store.SessionAllowRule, 0, len(rules)+len(wsRules))
	merged = append(merged, rules...)
	for _, r := range wsRules {
		merged = append(merged, store.SessionAllowRule{
			ToolName:   r.ToolName,
			Pattern:    r.Pattern,
			ScopeLevel: r.ScopeLevel,
		})
	}
	return merged
}

func (m *Manager) buildPolicyEvalRequest(ctx context.Context, run *activeRun, sess store.Session, tool tools.Tool, tc engine.ToolCall, userGoal string) policy.EvalRequest {
	rules := m.loadEffectiveAllowRules(ctx, run, sess)
	return m.buildPolicyEvalRequestWithRules(run, sess, tool, tc, rules, userGoal)
}

func (m *Manager) buildPolicyEvalRequestWithRules(run *activeRun, sess store.Session, tool tools.Tool, tc engine.ToolCall, rules []store.SessionAllowRule, userGoal string) policy.EvalRequest {
	allowPatterns, allowSubcommands := splitToolAllowRules(run, tc.Function.Name, rules)
	editedPath, targetScope := m.resolvePolicyEditedTarget(sess, tc.Function.Name, tc.Function.Arguments)
	settings := m.settings.Get()
	unattended := run != nil && run.unattended
	grantSessionID, boundSecrets := resolveRunSecretContext(run, sess.ID)
	rootSessionID := ""
	if !unattended {
		rootSessionID = grantSessionID
	}
	return policy.EvalRequest{
		SessionID:               sess.ID,
		RootSessionID:           rootSessionID,
		Mode:                    sess.ApprovalMode,
		ExecutionScope:          ResolveSessionExecutionScope(sess.ParamsJSON, settings),
		UserGoal:                userGoal,
		AdditionalRoots:         ResolveSessionAdditionalRoots(sess.ParamsJSON),
		WorkspaceRoot:           sess.WorkspacePath,
		RealHomeDir:             m.realHomeDir,
		ToolName:                tc.Function.Name,
		Mutating:                tool.Mutating(),
		ArgsJSON:                tc.Function.Arguments,
		Command:                 extractStringArg(tc.Function.Arguments, "command"),
		EditedPath:              editedPath,
		TargetScope:             targetScope,
		TargetURL:               extractStringArg(tc.Function.Arguments, "url"),
		SessionWebEnabled:       ResolveSessionWebEnabled(sess.ParamsJSON, settings),
		Autopilot:               resolveEvalAutopilot(run, sess),
		Unattended:              unattended,
		PlanMode:                ResolveSessionPlanMode(sess.ParamsJSON),
		VaultWorkspacePath:      extractStringArg(tc.Function.Arguments, "workspace_path"),
		SessionAllowRules:       allowPatterns,
		SessionAllowSubcommands: allowSubcommands,
		SecretsMeta:             m.snapshotSecretsMeta(context.Background(), rootSessionID),
		BoundSecrets:            boundSecrets,
		SessionSecretGrants:     m.snapshotSessionSecretGrants(grantSessionID),
	}
}

func splitToolAllowRules(run *activeRun, toolName string, rules []store.SessionAllowRule) (allowPatterns, allowSubcommands []string) {
	allowPatterns = make([]string, 0, len(rules))
	for _, r := range rules {
		if r.ToolName != toolName {
			continue
		}
		if r.ScopeLevel == store.ScopeSubcommand {
			allowSubcommands = append(allowSubcommands, r.Pattern)
		} else {
			allowPatterns = append(allowPatterns, r.Pattern)
		}
	}
	if run != nil {
		for _, g := range run.grants {
			if g.ToolName == toolName {
				allowPatterns = append(allowPatterns, g.Pattern)
			}
		}
	}
	return allowPatterns, allowSubcommands
}

func (m *Manager) resolvePolicyEditedTarget(sess store.Session, toolName, argsJSON string) (string, config.VirtualScope) {
	editedPath := extractStringArg(argsJSON, "path")
	if toolName == "download_file" {
		editedPath = extractStringArg(argsJSON, "dest_path")
	}
	targetScope := m.classifyLoopFileTargetScope(sess, editedPath)
	if targetScope == config.VirtualNone && toolName == "edit_file" && editedPath != "" {
		if norm, err := sandbox.NormalizeWorkspacePath(sess.WorkspacePath, editedPath); err == nil {
			editedPath = norm
		}
	}
	return editedPath, targetScope
}

func resolveRunSecretContext(run *activeRun, sessID string) (grantSessionID string, boundSecrets []string) {
	if run == nil {
		return sessID, nil
	}
	if run.parentSessionID != "" {
		return run.parentSessionID, run.boundSecrets
	}
	return sessID, run.boundSecrets
}

func (m *Manager) handlePendingToolApproval(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	toolRun store.ToolRun,
	evalRes policy.EvalResult,
	maxSteps, budget int,
) (approved, shouldContinue bool) {
	ok, denyCode, denyMsg := m.awaitToolApproval(ctx, run, sess, toolRun, evalRes, maxSteps, budget)
	if ctx.Err() != nil {
		now := m.nowFn().UTC()
		code := "CANCELLED"
		toolRun.Status = store.ToolRunCancelled
		toolRun.ErrorCode = &code
		toolRun.FinishedAt = &now
		_ = m.store.UpdateToolRun(context.Background(), toolRun)
		m.emitToolEvent(sess.ID, run.turnID, "tool.completed", toolRun)
		return false, false
	}
	if !ok {
		return false, m.finalizeDeniedToolRun(ctx, run, sess.ID, toolRun, denyCode, denyMsg)
	}
	return true, true
}

func (m *Manager) enforceSubagentToolAllowlist(ctx context.Context, run *activeRun, sessionID string, tc engine.ToolCall) bool {
	if run == nil || run.allowedTools == nil || slices.Contains(run.allowedTools, tc.Function.Name) {
		return true
	}
	errText := fmt.Sprintf("tool %q is not permitted for subagent role %q", tc.Function.Name, run.subagentRole)
	m.appendToolResultMessage(ctx, sessionID, tc.ID, tc.Function.Name, "", "", errText, true)
	return false
}

func (m *Manager) awaitToolApproval(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	toolRun store.ToolRun,
	evalRes policy.EvalResult,
	maxSteps, budget int,
) (approved bool, denyCode, denyMsg string) {
	settings := m.settings.Get()
	ttl := time.Duration(settings.Locked.ApprovalTTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = time.Duration(config.DefaultApprovalTTLSeconds) * time.Second
	}
	now := m.nowFn().UTC()
	risk := evalRes.Reason
	if risk == "" {
		risk = fmt.Sprintf("Tool %s requires user approval", toolRun.ToolName)
	}
	if run.parentSessionID != "" && run.subagentRole != "" {
		risk = fmt.Sprintf("[subagent:%s] %s", run.subagentRole, risk)
	}

	ap, err := m.store.CreateApproval(ctx, store.Approval{
		SessionID:   sess.ID,
		ToolRunID:   toolRun.ID,
		Decision:    store.ApprovalPending,
		RiskSummary: risk,
		CreatedAt:   now,
		ExpiresAt:   now.Add(ttl),
	})
	if err != nil {
		return false, "APPROVAL_ERROR", err.Error()
	}

	waitCh, err := m.broker.Register(ap.ID, sess.ID, ttl)
	if err != nil {
		return false, "APPROVAL_ERROR", err.Error()
	}
	m.mu.Lock()
	m.pendingMeta[ap.ID] = pendingApprovalMeta{
		canApproveSession: evalRes.CanApproveSession,
		allowPattern:      evalRes.AllowPattern,
		scopes:            evalRes.ApprovalScopes,
		toolName:          toolRun.ToolName,
	}
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.pendingMeta, ap.ID)
		m.mu.Unlock()
	}()

	_ = m.store.UpdateSessionStatus(ctx, sess.ID, store.SessionAwaitingApproval, store.PauseReasonNone, nil)
	m.emitSessionStatus(sess.ID, store.SessionAwaitingApproval, store.PauseReasonNone, run.step, maxSteps, sess.LastPromptTokens, budget)

	if view, gErr := m.store.GetApprovalView(ctx, ap.ID); gErr == nil {
		view.CanApproveSession = evalRes.CanApproveSession
		view.ApprovalScopes = toStoreScopes(evalRes.ApprovalScopes)
		view.PriorApprovals = m.countPriorApprovals(ctx, view)
		view.RiskSummary = vault.SanitizeApprovalDisplay(risk)
		dto := ToApprovalDTO(view)
		dto.ArgsPreview = vault.SanitizeApprovalDisplay(dto.ArgsPreview)
		payload, _ := json.Marshal(map[string]any{
			"turn_id":  run.turnID,
			"approval": dto,
		})
		m.hub.Publish(sess.ID, Event{
			TurnID:    run.turnID,
			Type:      "approval.requested",
			Payload:   payload,
			Timestamp: now,
		})
		if run.parentSessionID != "" {
			m.hub.Publish(run.parentSessionID, Event{
				Type:      "approval.requested",
				Payload:   payload,
				Timestamp: now,
			})
		}
	}

	return m.waitForApprovalOutcome(ctx, run, sess, ap, maxSteps, budget, waitCh)
}

func (m *Manager) waitForApprovalOutcome(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	ap store.Approval,
	maxSteps, budget int,
	waitCh <-chan policy.ApprovalOutcome,
) (approved bool, denyCode, denyMsg string) {
	sessionID := sess.ID
	approvalID := ap.ID
	select {
	case outcome := <-waitCh:
		if ctx.Err() != nil {
			_ = m.store.CancelPendingApproval(context.Background(), approvalID, m.nowFn().UTC())
			return false, "CANCELLED", "Turn stopped while awaiting approval."
		}
		_ = m.store.UpdateSessionStatus(ctx, sessionID, store.SessionRunning, store.PauseReasonNone, nil)
		lastPrompt := sess.LastPromptTokens
		if refreshed, err := m.store.GetSession(ctx, sessionID); err == nil {
			lastPrompt = refreshed.LastPromptTokens
		}
		m.emitSessionStatus(sessionID, store.SessionRunning, store.PauseReasonNone, run.step, maxSteps, lastPrompt, budget)
		switch outcome.Resolution {
		case policy.ResolutionApproveOnce, policy.ResolutionApproveSession:
			return true, "", ""
		case policy.ResolutionDeny:
			return false, "USER_DENIED", "Tool execution was denied by the user."
		default:
			resolvedAt := outcome.ResolvedAt
			if resolvedAt.Before(ap.ExpiresAt) {
				resolvedAt = ap.ExpiresAt
			}
			if resolved, rErr := m.store.ResolveApproval(context.Background(), approvalID, store.ApprovalExpired, resolvedAt); rErr == nil {
				payload, _ := json.Marshal(map[string]any{
					"approval_id": resolved.ID,
					"tool_run_id": resolved.ToolRunID,
					"decision":    string(resolved.Decision),
					"resolved_at": FormatTime(resolvedAt),
				})
				m.hub.Publish(sessionID, Event{
					Type:      "approval.resolved",
					Payload:   payload,
					Timestamp: resolvedAt,
				})
			}
			return false, "APPROVAL_EXPIRED", "Approval gate expired before user decision."
		}
	case <-ctx.Done():
		_ = m.store.CancelPendingApproval(context.Background(), approvalID, m.nowFn().UTC())
		return false, "CANCELLED", "Turn stopped while awaiting approval."
	}
}

func (m *Manager) runAuthorizedTool(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	tool tools.Tool,
	toolRun store.ToolRun,
	tc engine.ToolCall,
	userGoal string,
	maxSteps, budget int,
	allowHostExec, fullAccessEnv bool,
) bool {
	startedAt := m.nowFn().UTC()
	toolRun.Status = store.ToolRunRunning
	toolRun.StartedAt = &startedAt
	_ = m.store.UpdateToolRun(ctx, toolRun)
	run.addActiveTool(toolRun.ID)
	defer run.removeActiveTool(toolRun.ID)
	m.emitToolEvent(sess.ID, run.turnID, "tool.started", toolRun)

	if tool.Mutating() && sess.WorkspacePath != "" {
		wsLock := m.workspaceLock(sess.WorkspacePath)
		wsLock.Lock()
		defer wsLock.Unlock()
	}

	settings := m.settings.Get()
	_, artifactsDir, _ := m.SessionArtifactPaths(ctx, sess)
	bundle, err := OpenSessionJailBundleForArtifacts(
		sess.WorkspacePath,
		sess.ID,
		artifactsDir,
		filepath.Join(m.dataDir, "scratch", sess.ID, "work"),
		m.dataDir,
		settings,
		sess.ParamsJSON,
		allowHostExec,
	)
	if err != nil {
		return m.finalizeToolError(ctx, run, sess.ID, toolRun, tc, "WORKSPACE_ERROR", err.Error())
	}
	jail := bundle.Jail
	defer func() { _ = jail.Close() }()

	throttler := newOutputThrottler(m.hub, sess.ID, run.turnID, toolRun.ID, m.nowFn)
	env := m.buildToolExecEnv(run, sess, toolRun, bundle, settings, userGoal, maxSteps, budget, allowHostExec, fullAccessEnv, throttler)

	budgeted, execErr := m.tools.Execute(ctx, env, tc.Function.Name, json.RawMessage(tc.Function.Arguments))
	throttler.Flush()
	return m.applyToolExecutionResult(ctx, run, sess, toolRun, tc, budgeted, execErr)
}

func (m *Manager) buildToolExecEnv(
	run *activeRun,
	sess store.Session,
	toolRun store.ToolRun,
	bundle SessionJailBundle,
	settings config.Settings,
	userGoal string,
	maxSteps, budget int,
	allowHostExec, fullAccessEnv bool,
	throttler *outputThrottler,
) tools.ExecEnv {
	jail := bundle.Jail
	redactor, actorKind, actorID := resolveRunVaultActor(run, sess.ID)
	onOutput := wrapRedactedOutputCallback(run, redactor, throttler.Push)
	return tools.ExecEnv{
		SessionID:               sess.ID,
		QwgSessionIDs:           EpisodicShardIDs(sess.ID, sess.QwgSessionID),
		RequestID:               "req_" + store.NewID(),
		UserGoal:                userGoal,
		WorkspaceRoot:           jail.WorkspacePath(),
		AgentDataDir:            m.agentDataDir,
		RealHomeDir:             m.realHomeDir,
		Jail:                    jail,
		ExecutionScope:          bundle.Scope,
		AdditionalRoots:         bundle.AdditionalRoots,
		EnvAllowlist:            settings.Locked.ShellEnvAllowlist,
		EnvVars:                 settings.Ergonomic.ShellEnvVars,
		SandboxExtraReadPaths:   settings.Locked.SandboxExtraReadPaths,
		SandboxExtraWritePaths:  append(append([]string{}, settings.Locked.SandboxExtraWritePaths...), bundle.AdditionalRoots...),
		AllowBackgroundLoopback: settings.Locked.AllowBackgroundLoopback,
		AllowHostExec:           allowHostExec,
		FullAccessHostEnv:       fullAccessEnv,
		Processes:               m.processes,
		WebToolsEnabled:         ResolveSessionWebEnabled(sess.ParamsJSON, settings),
		WebSearchProvider:       settings.Ergonomic.WebSearchProvider,
		WebSearchEndpoint:       settings.Locked.WebSearchEndpoint,
		WebDomainAllowlist:      settings.Locked.WebDomainAllowlist,
		WebDomainDenylist:       settings.Locked.WebDomainDenylist,
		MaxDownloadBytes:        settings.Locked.MaxDownloadBytes,
		ToolTimeout:             time.Duration(settings.Ergonomic.ToolTimeoutSeconds) * time.Second,
		OnOutput:                onOutput,
		OnProcessesChanged:      func() { m.emitProcessesUpdated(sess.ID) },
		OnSkillsReloaded: func(summary config.SkillReloadSummary) {
			m.applySkillReloadToSessions(sess.WorkspacePath, summary)
			m.publishSkillsUpdated(sess.ID, sess.WorkspacePath, summary)
		},
		OnPlanUpdated: func(plan store.SessionPlan) {
			payload, _ := json.Marshal(map[string]any{
				"turn_id": run.turnID,
				"plan":    ToPlanDTO(&plan),
			})
			m.hub.Publish(sess.ID, Event{
				TurnID:    run.turnID,
				Type:      "plan.updated",
				Payload:   payload,
				Timestamp: m.nowFn().UTC(),
			})
		},
		AskUser: func(callCtx context.Context, req tools.AskUserRequest) (tools.AskUserResponse, error) {
			return m.awaitUserQuestion(callCtx, run, sess, toolRun, maxSteps, budget, req)
		},
		RequestSecret: func(callCtx context.Context, req tools.SecretRequestPayload) (tools.SecretRequestResult, error) {
			return m.awaitSecretRequest(callCtx, run, sess, toolRun, maxSteps, budget, req)
		},
		Redactor:  redactor,
		ActorKind: actorKind,
		ActorID:   actorID,
		DelegateTask: func(callCtx context.Context, req tools.DelegateTaskRequest) (tools.DelegateTaskResult, error) {
			return m.subagents.handleDelegateTask(callCtx, run, sess, req)
		},
		ManageAutomation: func(callCtx context.Context, rawArgs json.RawMessage) (json.RawMessage, error) {
			if run != nil && run.unattended {
				return nil, errors.New("manage_automation is disabled inside unattended automation runs")
			}
			if run != nil && run.subagentDepth > 0 {
				return nil, errors.New("manage_automation is only available in root interactive sessions")
			}
			hp := m.automationHandler.Load()
			if hp == nil || *hp == nil {
				return nil, errors.New("manage_automation handler is not configured")
			}
			return (*hp)(callCtx, sess.ID, sess.WorkspacePath, rawArgs)
		},
		ManageMCPServers: func(callCtx context.Context, rawArgs json.RawMessage) (json.RawMessage, error) {
			if run != nil && run.unattended {
				return nil, errors.New("manage_mcp_servers is disabled inside unattended automation runs")
			}
			if run != nil && run.subagentDepth > 0 {
				return nil, errors.New("manage_mcp_servers is only available in root interactive sessions")
			}
			hp := m.mcpServersHandler.Load()
			if hp == nil || *hp == nil {
				return nil, errors.New("manage_mcp_servers handler is not configured")
			}
			return (*hp)(callCtx, sess.ID, sess.WorkspacePath, rawArgs)
		},
	}
}

func (m *Manager) applyToolExecutionResult(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	toolRun store.ToolRun,
	tc engine.ToolCall,
	budgeted tools.BudgetedOutput,
	execErr error,
) bool {
	finishedAt := m.nowFn().UTC()
	toolRun.FinishedAt = &finishedAt
	if run != nil && run.redactor != nil {
		budgeted.OutputInline = run.redactor.RedactString(budgeted.OutputInline)
		budgeted.LLMExcerpt = run.redactor.RedactString(budgeted.LLMExcerpt)
		if execErr != nil {
			execErr = errors.New(run.redactor.RedactString(execErr.Error()))
		}
	}
	applyBudgetedFieldsToToolRun(&toolRun, budgeted)
	m.emitToolWarnings(sess, toolRun, budgeted)

	isErr, excerpt := classifyToolOutcome(ctx, &toolRun, budgeted, execErr)
	if !isErr {
		m.handleEditFilePostExec(ctx, run, sess, toolRun, budgeted.Edit)
	}

	_ = m.store.UpdateToolRun(context.Background(), toolRun)
	m.emitToolEvent(sess.ID, run.turnID, "tool.completed", toolRun)

	if toolRun.ToolName == "run_shell" {
		m.trackShellWorktree(sess.ID, sess.WorkspacePath, extractStringArg(tc.Function.Arguments, "cwd"))
		if !isErr && ctx.Err() == nil {
			rootID, _, _ := m.SessionArtifactPaths(ctx, sess)
			m.ReconcileSessionArtifacts(ctx, rootID, nil)
		}
	}

	if ctx.Err() == nil {
		m.appendToolResultMessage(ctx, sess.ID, tc.ID, tc.Function.Name, toolRun.ID, budgeted.OutputBlobID, truncateUTF8Bytes(excerpt, tools.MaxLLMExcerptBytes), isErr)
	}
	errCode := ""
	if toolRun.ErrorCode != nil {
		errCode = *toolRun.ErrorCode
	}
	if ctx.Err() == nil {
		m.recordAutopilotToolOutcome(run, tc, toolRun.ExitCode, errCode, isErr, excerpt)
	}
	return isErr
}

func (m *Manager) handleEditFilePostExec(ctx context.Context, run *activeRun, sess store.Session, toolRun store.ToolRun, edit *tools.EditMeta) {
	if toolRun.Status != store.ToolRunSucceeded || toolRun.ToolName != "edit_file" || edit == nil {
		return
	}
	switch edit.Scope {
	case config.VirtualNone:
		_ = m.store.IncrementSummaryFiles(ctx, sess.ID, 1)
		if strings.EqualFold(filepath.Base(strings.TrimSpace(edit.Path)), "SKILL.md") {
			_ = m.ReloadSkills(sess.ID, sess.WorkspacePath)
		}
	case config.VirtualArtifacts:
		rootID, _, subNS := m.SessionArtifactPaths(ctx, sess)
		_, rel, _ := config.ClassifyVirtualPath(edit.Path)
		if subNS != "" && rel != "." && rel != "" {
			rel = "subagents/" + subNS + "/" + rel
		}
		m.ReconcileSessionArtifacts(ctx, rootID, &ArtifactOriginHint{
			RelPath:      rel,
			TurnID:       run.turnID,
			MsgID:        toolRun.MessageID,
			ToolRunID:    toolRun.ID,
			BeforeBlobID: edit.BeforeBlobID,
			AfterBlobID:  edit.AfterBlobID,
		})
	case config.VirtualScratch:
		// Scratchpad edits are intentionally excluded from SQLite session_artifacts indexing.
	}
}

// ActiveWorktree returns the linked-worktree path the session most recently
// executed a run_shell command inside, or "" when none is tracked.
func (m *Manager) ActiveWorktree(sessionID string) string {
	m.worktreeMu.Lock()
	defer m.worktreeMu.Unlock()
	return m.activeWorktrees[sessionID]
}

// trackShellWorktree records the active linked worktree for a session after a
// run_shell execution and emits a session.context SSE event when it changes.
// A cwd inside a linked worktree sets the context; a cwd at the workspace root
// clears it; any other workspace subdirectory leaves it unchanged. An empty cwd
// (parameter omitted) also leaves it unchanged.
func (m *Manager) classifyLoopFileTargetScope(sess store.Session, rawPath string) config.VirtualScope {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return config.VirtualNone
	}
	if vScope, _, err := config.ClassifyVirtualPath(trimmed); err == nil && vScope != config.VirtualNone {
		return vScope
	}
	if !filepath.IsAbs(trimmed) {
		return config.VirtualNone
	}
	clean := filepath.Clean(trimmed)
	_, artDir, _ := m.SessionArtifactPaths(context.Background(), sess)
	if artDir != "" && (clean == artDir || config.IsPathContained(clean, artDir)) {
		return config.VirtualArtifacts
	}
	workDir := filepath.Join(m.dataDir, "scratch", sess.ID, "work")
	if clean == workDir || config.IsPathContained(clean, workDir) {
		return config.VirtualScratch
	}
	return config.VirtualNone
}

func (m *Manager) trackShellWorktree(sessionID, workspaceRoot, cwd string) {
	cwd = strings.TrimSpace(cwd)
	if cwd == "" || workspaceRoot == "" {
		return
	}
	if vScope, _, _ := config.ClassifyVirtualPath(cwd); vScope != config.VirtualNone {
		return
	}
	if !filepath.IsAbs(cwd) {
		cwd = filepath.Join(workspaceRoot, cwd)
	}
	inWorktree := config.ReadGitWorktreeName(cwd) != ""
	atRoot := isSamePath(cwd, workspaceRoot)
	if !inWorktree && !atRoot {
		return
	}

	m.worktreeMu.Lock()
	prev, had := m.activeWorktrees[sessionID]
	if inWorktree {
		if had && prev == cwd {
			m.worktreeMu.Unlock()
			return
		}
		m.activeWorktrees[sessionID] = cwd
	} else {
		if !had {
			m.worktreeMu.Unlock()
			return
		}
		delete(m.activeWorktrees, sessionID)
	}
	m.worktreeMu.Unlock()

	reportPath := workspaceRoot
	if inWorktree {
		reportPath = cwd
	}
	m.emitSessionContext(sessionID, workspaceRoot, config.ReadGitBranch(reportPath), config.ReadGitWorktreeName(reportPath))
}

// emitSessionContext publishes the session.context SSE event so the WebUI context
// pill reflects the active worktree branch without waiting for a session refetch.
func (m *Manager) emitSessionContext(sessionID, workspaceRoot, branch, worktree string) {
	payload, _ := json.Marshal(map[string]any{
		"git_branch":     branch,
		"git_worktree":   worktree,
		"workspace_root": workspaceRoot,
	})
	m.hub.Publish(sessionID, Event{
		Type:      "session.context",
		Payload:   payload,
		Timestamp: m.nowFn().UTC(),
	})
}

func isSamePath(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

func applyBudgetedFieldsToToolRun(toolRun *store.ToolRun, budgeted tools.BudgetedOutput) {
	toolRun.OutputBytes = budgeted.OutputBytes
	toolRun.ExitCode = budgeted.ExitCode
	if budgeted.OutputInline != "" {
		s := budgeted.OutputInline
		toolRun.OutputInline = &s
	}
	if budgeted.OutputBlobID != "" {
		s := budgeted.OutputBlobID
		toolRun.OutputBlobID = &s
	}
	if budgeted.ErrorCode != "" {
		s := budgeted.ErrorCode
		toolRun.ErrorCode = &s
	}
	if budgeted.Edit != nil {
		applyEditMetaToToolRun(toolRun, budgeted.Edit)
	}
}

func (m *Manager) emitToolWarnings(sess store.Session, toolRun store.ToolRun, budgeted tools.BudgetedOutput) {
	if budgeted.InjectionScreened {
		m.emitWarning(sess.ID, "INJECTION_SCREENED", "Prompt-injection content was filtered from tool output.", map[string]any{
			"tool_run_id":     toolRun.ID,
			"tool_name":       toolRun.ToolName,
			"filtered_count":  len(budgeted.FilteredChunks),
			"filtered_chunks": budgeted.FilteredChunks,
		})
	}
	if budgeted.VaultDenied {
		m.emitWarning(sess.ID, "VAULT_UNAUTHORIZED", "Workspace is not authorized for Qwegn Engine Vault.", map[string]any{
			"workspace_root": sess.WorkspacePath,
		})
	}
}

func classifyToolOutcome(
	ctx context.Context,
	toolRun *store.ToolRun,
	budgeted tools.BudgetedOutput,
	execErr error,
) (isErr bool, excerpt string) {
	excerpt = budgeted.LLMExcerpt
	switch {
	case ctx.Err() != nil:
		toolRun.Status = store.ToolRunCancelled
		code := "CANCELLED"
		toolRun.ErrorCode = &code
	case errors.Is(execErr, sandbox.ErrTimeout) || budgeted.ErrorCode == "TIMEOUT":
		toolRun.Status = store.ToolRunTimedOut
		code := "TIMEOUT"
		toolRun.ErrorCode = &code
		isErr = true
		if excerpt == "" {
			excerpt = "Tool execution timed out."
		}
	case execErr != nil:
		toolRun.Status = store.ToolRunFailed
		isErr = true
		if excerpt == "" {
			excerpt = execErr.Error()
		} else {
			excerpt = excerpt + "\n[error: " + execErr.Error() + "]"
		}
	case budgeted.ExitCode != nil && *budgeted.ExitCode != 0:
		toolRun.Status = store.ToolRunFailed
		isErr = true
	default:
		toolRun.Status = store.ToolRunSucceeded
	}
	return isErr, excerpt
}

func applyEditMetaToToolRun(toolRun *store.ToolRun, edit *tools.EditMeta) {
	p := edit.Path
	act := edit.Action
	diff := truncateUTF8Bytes(edit.UnifiedDiff, tools.MaxInlineOutputBytes)
	toolRun.EditedPath = &p
	toolRun.EditAction = &act
	toolRun.DiffUnified = &diff
	if edit.BeforeBlobID != "" {
		b := edit.BeforeBlobID
		toolRun.BeforeBlobID = &b
	}
	if edit.AfterBlobID != "" {
		a := edit.AfterBlobID
		toolRun.AfterBlobID = &a
	}
}

func (m *Manager) finalizeDeniedToolRun(
	ctx context.Context,
	run *activeRun,
	sessionID string,
	toolRun store.ToolRun,
	errorCode, reason string,
) bool {
	now := m.nowFn().UTC()
	toolRun.Status = store.ToolRunDenied
	if errorCode != "" {
		toolRun.ErrorCode = &errorCode
	}
	if reason != "" {
		toolRun.OutputInline = &reason
		toolRun.OutputBytes = int64(len(reason))
	}
	toolRun.FinishedAt = &now
	_ = m.store.UpdateToolRun(ctx, toolRun)
	m.emitToolEvent(sessionID, run.turnID, "tool.completed", toolRun)
	m.appendToolResultMessage(ctx, sessionID, toolRun.ToolCallID, toolRun.ToolName, toolRun.ID, "", "Tool call denied: "+reason, true)
	m.recordAutopilotToolOutcome(run, engine.ToolCall{
		ID:       toolRun.ToolCallID,
		Function: engine.ToolCallFunction{Name: toolRun.ToolName, Arguments: toolRun.ArgsJSON},
	}, nil, errorCode, true, reason)
	return true
}

func (m *Manager) finalizeToolError(
	ctx context.Context,
	run *activeRun,
	sessionID string,
	toolRun store.ToolRun,
	tc engine.ToolCall,
	errorCode, msg string,
) bool {
	now := m.nowFn().UTC()
	toolRun.Status = store.ToolRunFailed
	toolRun.ErrorCode = &errorCode
	toolRun.OutputInline = &msg
	toolRun.OutputBytes = int64(len(msg))
	toolRun.FinishedAt = &now
	_ = m.store.UpdateToolRun(ctx, toolRun)
	m.emitToolEvent(sessionID, run.turnID, "tool.completed", toolRun)
	m.appendToolResultMessage(ctx, sessionID, tc.ID, tc.Function.Name, toolRun.ID, "", msg, true)
	m.recordAutopilotToolOutcome(run, tc, nil, errorCode, true, msg)
	return true
}

func (m *Manager) appendToolResultMessage(
	ctx context.Context,
	sessionID, toolCallID, toolName, toolRunID, outputBlobID, excerpt string,
	isErr bool,
) {
	metaBytes, _ := json.Marshal(map[string]any{
		"tool_call_id":   toolCallID,
		"tool_name":      toolName,
		"tool_run_id":    toolRunID,
		"output_blob_id": outputBlobID,
		"is_error":       isErr,
	})
	metaStr := string(metaBytes)
	part := store.MessagePart{
		ID:          store.NewID(),
		Seq:         1,
		Kind:        store.PartToolResult,
		TextBody:    &excerpt,
		PayloadJSON: &metaStr,
	}
	if outputBlobID != "" {
		b := outputBlobID
		part.BlobID = &b
	}
	_, _ = m.store.AppendMessage(ctx, store.Message{
		SessionID: sessionID,
		Role:      store.RoleTool,
	}, []store.MessagePart{part})
}

// hostReasonPrefix marks Host Mode escalations in the persisted guard reason so the
// approval card badges them and IsHostApprovalReason can recognize them on reload.
func hostReasonPrefix(evalRes policy.EvalResult) string {
	switch {
	case evalRes.AllowHostExec:
		return "[host]"
	case evalRes.HostApprovalRequired:
		return "[host approval]"
	default:
		return ""
	}
}

func buildInitialToolRun(
	sessionID, messageID string,
	tc engine.ToolCall,
	tool tools.Tool,
	evalRes policy.EvalResult,
) store.ToolRun {
	verdict := store.GuardVerdict(evalRes.GuardVerdict)
	if verdict == "" {
		verdict = store.GuardVerdictSkipped
	}
	var conf *float64
	if verdict != store.GuardVerdictSkipped {
		c := evalRes.GuardConfidence
		conf = &c
	}
	var reason *string
	if prefix := hostReasonPrefix(evalRes); prefix != "" {
		r := prefix
		if evalRes.GuardReason != "" {
			r += " " + evalRes.GuardReason
		}
		reason = &r
	} else if evalRes.GuardReason != "" {
		r := evalRes.GuardReason
		reason = &r
	}
	status := store.ToolRunRunning
	switch evalRes.Decision {
	case policy.DecisionAsk:
		status = store.ToolRunPendingApproval
	case policy.DecisionDeny:
		status = store.ToolRunDenied
	case policy.DecisionUnknown, policy.DecisionAllow:
	}
	return store.ToolRun{
		ToolCallID:      tc.ID,
		SessionID:       sessionID,
		MessageID:       messageID,
		Source:          tool.Source(),
		ServerName:      tool.ServerName(),
		ToolName:        tc.Function.Name,
		ArgsJSON:        tc.Function.Arguments,
		GuardVerdict:    verdict,
		GuardConfidence: conf,
		GuardReason:     reason,
		GuardRedLine:    evalRes.GuardRedLine,
		GuardDegraded:   evalRes.GuardDegraded,
		Status:          status,
	}
}

type outputThrottler struct {
	hub       *EventHub
	sessionID string
	turnID    string
	toolRunID string
	nowFn     func() time.Time

	mu       sync.Mutex
	stream   string
	buf      strings.Builder
	lastEmit time.Time
}

func newOutputThrottler(hub *EventHub, sessionID, turnID, toolRunID string, nowFn func() time.Time) *outputThrottler {
	return &outputThrottler{
		hub:       hub,
		sessionID: sessionID,
		turnID:    turnID,
		toolRunID: toolRunID,
		nowFn:     nowFn,
	}
}

func (t *outputThrottler) Push(stream string, chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.stream != "" && t.stream != stream && t.buf.Len() > 0 {
		t.emitLocked(false)
	}
	t.stream = stream
	t.buf.Write(chunk)

	now := t.nowFn().UTC()
	if t.buf.Len() >= toolOutputMaxChunkBytes || now.Sub(t.lastEmit) >= toolOutputThrottleInterval {
		t.emitLocked(false)
	}
}

func (t *outputThrottler) Flush() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.buf.Len() > 0 {
		t.emitLocked(false)
	}
}

func (t *outputThrottler) emitLocked(truncated bool) {
	raw := t.buf.String()
	t.buf.Reset()
	if raw == "" {
		return
	}
	if len(raw) > toolOutputMaxChunkBytes {
		raw = truncateUTF8Bytes(raw, toolOutputMaxChunkBytes)
		truncated = true
	}
	stream := t.stream
	if stream == "" {
		stream = "stdout"
	}
	now := t.nowFn().UTC()
	t.lastEmit = now
	payload, _ := json.Marshal(map[string]any{
		"turn_id":     t.turnID,
		"tool_run_id": t.toolRunID,
		"stream":      stream,
		"chunk":       raw,
		"truncated":   truncated,
	})
	t.hub.Publish(t.sessionID, Event{
		TurnID:    t.turnID,
		Type:      "tool.output",
		Payload:   payload,
		Timestamp: now,
	})
}
