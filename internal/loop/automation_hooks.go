package loop

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/policy"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

// AutomationToolHandler executes manage_automation tool calls originating from root interactive sessions.
type AutomationToolHandler func(ctx context.Context, sessionID, workspacePath string, rawArgs json.RawMessage) (json.RawMessage, error)

// AutomationTurnRequest configures one unattended background automation turn.
type AutomationTurnRequest struct {
	SessionID    string
	AutomationID string
	Prompt       string
	MaxSteps     int
	MaxTokensIn  int // delta budget vs session baseline; 0 = unbounded
	MaxTokensOut int // delta budget vs session baseline; 0 = unbounded
	Grants       []store.SessionAllowRule
	BoundSecrets []string
	OnActivity   func()
}

// AutomationTurnResult reports the terminal outcome of an unattended automation turn.
type AutomationTurnResult struct {
	SessionID      string
	Status         store.SessionStatus
	PauseReason    store.PauseReason
	AssistantText  string
	TokensInput    int
	TokensOutput   int
	PermissionHits []string
	ErrorCode      string
	ErrorText      string
}

// HarvestedGrantCandidate represents one permission harvested from a completed dry-run session.
type HarvestedGrantCandidate struct {
	ToolName    string
	Pattern     string
	BlastRadius string
	Source      string // "approved_session" or "approved_once"
	Warning     string
}

// SetAutomationHandler registers (or clears when nil) the post-prefix manage_automation tool handler.
func (m *Manager) SetAutomationHandler(h AutomationToolHandler) {
	if h == nil {
		m.automationHandler.Store(nil)
		return
	}
	fn := h
	m.automationHandler.Store(&fn)
}

// HasInteractiveActiveRun reports whether any non-automation turn (or its subagent) is active.
func (m *Manager) HasInteractiveActiveRun() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, run := range m.activeRuns {
		if !run.unattended {
			return true
		}
	}
	return false
}

// IsWorkspaceBusy reports whether any active turn (interactive or automation) is running inside workspacePath.
func (m *Manager) IsWorkspaceBusy(ctx context.Context, workspacePath string) bool {
	target := strings.TrimSpace(workspacePath)
	if target == "" {
		return false
	}
	m.mu.Lock()
	ids := make([]string, 0, len(m.activeRuns))
	for id := range m.activeRuns {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		if sess, err := m.store.GetSession(ctx, id); err == nil && sess.WorkspacePath == target {
			return true
		}
	}
	return false
}

// StartAutomationTurn launches an unattended background turn on an existing automation session.
// Cancelling ctx stops the active run, cancels pending brokers/subagents, kills session processes,
// and resolves the returned size-1 result channel.
func (m *Manager) StartAutomationTurn(ctx context.Context, req AutomationTurnRequest) (<-chan AutomationTurnResult, error) {
	if strings.TrimSpace(req.SessionID) == "" || strings.TrimSpace(req.Prompt) == "" {
		return nil, errors.New("loop: automation turn requires session_id and prompt")
	}
	if _, err := m.verifySessionAcceptsTurn(ctx, req.SessionID); err != nil {
		return nil, err
	}
	baseIn, baseOut := m.tokenBaseline(ctx, req.SessionID)
	run, turnCtx, err := m.claimActiveRunWith(req.SessionID, func(r *activeRun) {
		r.unattended = true
		r.autopilot = true
		r.grants = slices.Clone(req.Grants)
		r.boundSecrets = slices.Clone(req.BoundSecrets)
		r.automationID = req.AutomationID
		r.onActivity = req.OnActivity
		r.tokenCapIn = req.MaxTokensIn
		r.tokenCapOut = req.MaxTokensOut
		r.tokenBaseIn = baseIn
		r.tokenBaseOut = baseOut
	})
	if err != nil {
		return nil, err
	}

	userMsg, parts, err := m.persistUserTurn(ctx, req.SessionID, TurnRequest{Content: req.Prompt})
	if err != nil {
		m.abortActiveRun(req.SessionID, run)
		return nil, err
	}
	m.publishTurnStarted(req.SessionID, run, &userMsg, parts, "")

	resCh := make(chan AutomationTurnResult, 1)
	m.wg.Go(func() {
		var stopCancel func() bool
		if ctx != nil && ctx.Done() != nil {
			stopCancel = context.AfterFunc(ctx, func() {
				run.stopReason.CompareAndSwap(nil, "shutdown")
				run.cancel()
				m.broker.CancelSession(req.SessionID)
				m.qBroker.CancelSession(req.SessionID)
				m.subagents.CancelParent(req.SessionID)
			})
		}
		defer func() {
			if stopCancel != nil {
				stopCancel()
			}
		}()

		m.executeTurn(turnCtx, run, req.Prompt, req.MaxSteps)
		if m.processes != nil {
			m.processes.KillSession(req.SessionID)
		}
		out := m.collectAutomationOutcome(req.SessionID, ctx.Err())
		if run.finishCode != "" {
			out.ErrorCode = run.finishCode
			out.ErrorText = run.finishText
		}
		if run.redactor != nil {
			out.AssistantText = run.redactor.RedactString(out.AssistantText)
			out.ErrorText = run.redactor.RedactString(out.ErrorText)
			for i := range out.PermissionHits {
				out.PermissionHits[i] = run.redactor.RedactString(out.PermissionHits[i])
			}
			run.redactor.Clear()
		}
		resCh <- out
		close(resCh)
	})
	return resCh, nil
}

func (m *Manager) tokenBaseline(ctx context.Context, sessionID string) (int, int) {
	if sess, err := m.store.GetSession(ctx, sessionID); err == nil {
		return sess.TokensInput, sess.TokensOutput
	}
	return 0, 0
}

func (m *Manager) collectAutomationOutcome(sessionID string, parentCtxErr error) AutomationTurnResult {
	bgCtx := context.Background()
	out := AutomationTurnResult{SessionID: sessionID}
	if sess, err := m.store.GetSession(bgCtx, sessionID); err == nil {
		out.Status = sess.Status
		out.PauseReason = sess.PauseReason
		out.TokensInput = sess.TokensInput
		out.TokensOutput = sess.TokensOutput
	}
	if msgs, partsByMsg, err := m.store.ListMessages(bgCtx, sessionID); err == nil {
		out.AssistantText = lastAssistantText(msgs, partsByMsg)
	}
	if runs, err := m.store.ListToolRuns(bgCtx, sessionID); err == nil {
		out.PermissionHits = collectPermissionHits(runs)
	}
	if parentCtxErr != nil && out.ErrorCode == "" {
		out.ErrorCode = "CANCELLED"
		out.ErrorText = parentCtxErr.Error()
	}
	return out
}

func lastAssistantText(msgs []store.Message, partsByMsg map[string][]store.MessagePart) string {
	for _, msg := range slices.Backward(msgs) {
		if msg.Role != store.RoleAssistant {
			continue
		}
		var sb strings.Builder
		for _, p := range partsByMsg[msg.ID] {
			if p.Kind == store.PartText && p.TextBody != nil {
				sb.WriteString(*p.TextBody)
			}
		}
		return strings.TrimSpace(sb.String())
	}
	return ""
}

func collectPermissionHits(runs []store.ToolRun) []string {
	var hits []string
	seen := make(map[string]struct{})
	for _, tr := range runs {
		if tr.ErrorCode == nil || *tr.ErrorCode != policy.ErrCodeUnattendedPermissionRequired {
			continue
		}
		key := tr.ToolName
		if tr.OutputInline != nil && strings.TrimSpace(*tr.OutputInline) != "" {
			key = tr.ToolName + ": " + strings.TrimSpace(*tr.OutputInline)
		}
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			hits = append(hits, key)
		}
	}
	return hits
}

// StartDryRunTurn starts an interactive ask-mode dry-run turn on sessionID.
// When the turn ends (or is cancelled), onDone receives harvested permission candidates.
func (m *Manager) StartDryRunTurn(
	ctx context.Context,
	sessionID, prompt string,
	onDone func(res AutomationTurnResult, harvested []HarvestedGrantCandidate),
) (TurnInfo, error) {
	info, run, err := m.startTurn(ctx, sessionID, TurnRequest{Content: prompt})
	if err != nil {
		return TurnInfo{}, err
	}
	if onDone != nil && run != nil {
		m.wg.Go(func() {
			<-run.done
			outcome := m.collectAutomationOutcome(sessionID, nil)
			harvested := m.HarvestDryRunGrants(context.Background(), sessionID)
			onDone(outcome, harvested)
		})
	}
	return info, nil
}

// HarvestDryRunGrants extracts two-tier permission grant candidates from a dry-run session:
// active grants from session_allow_rules (approved_session) and 1-click candidates from approved_once approvals.
func (m *Manager) HarvestDryRunGrants(ctx context.Context, sessionID string) []HarvestedGrantCandidate {
	var out []HarvestedGrantCandidate
	seen := make(map[string]struct{})
	add := func(toolName, pattern, source, cmdText string) {
		clean, blast, ok := policy.SanitizeHarvestedPattern(pattern, toolName)
		if !ok {
			return
		}
		key := toolName + "\x00" + clean
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		warning := ""
		if toolName == "run_shell" && cmdText != "" {
			if reason, highRisk := policy.HasHighRiskShellCommand(cmdText, m.realHomeDir); highRisk {
				warning = reason
			}
		}
		out = append(out, HarvestedGrantCandidate{
			ToolName:    toolName,
			Pattern:     clean,
			BlastRadius: blast,
			Source:      source,
			Warning:     warning,
		})
	}

	if rules, err := m.store.ListSessionAllowRules(ctx, sessionID); err == nil {
		for _, r := range rules {
			add(r.ToolName, r.Pattern, "approved_session", shellCmdFromAllowRule(r))
		}
	}
	if approvals, err := m.store.ListSessionApprovals(ctx, sessionID); err == nil {
		for _, ap := range approvals {
			m.harvestApprovalGrant(ap, add)
		}
	}
	return out
}

func shellCmdFromAllowRule(r store.SessionAllowRule) string {
	if r.ToolName == "run_shell" {
		if rest, ok := strings.CutPrefix(r.Pattern, "shell:"); ok {
			return strings.TrimSpace(rest)
		}
	}
	return ""
}

func (m *Manager) harvestApprovalGrant(ap store.ApprovalView, add func(toolName, pattern, source, cmdText string)) {
	if ap.Decision != store.ApprovalApprovedOnce && ap.Decision != store.ApprovalApprovedSession {
		return
	}
	canApprove, pat, _ := m.approvalEligibility(ap)
	if !canApprove || pat == "" {
		return
	}
	if ap.ToolName == "call_mcp_tool" && pat == "call_mcp_tool" {
		pat = extractScopedMCPPattern(ap.ArgsJSON)
	}
	source := "approved_once"
	if ap.Decision == store.ApprovalApprovedSession {
		source = "approved_session"
	}
	cmdText := ""
	if ap.ToolName == "run_shell" {
		cmdText = extractStringArg(ap.ArgsJSON, "command")
	}
	add(ap.ToolName, pat, source, cmdText)
}

func extractScopedMCPPattern(argsJSON string) string {
	var env struct {
		ServerName string `json:"server_name"`
		Server     string `json:"server"`
		ToolName   string `json:"tool_name"`
		Tool       string `json:"tool"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &env); err != nil {
		return ""
	}
	server := strings.TrimSpace(env.ServerName)
	if server == "" {
		server = strings.TrimSpace(env.Server)
	}
	tool := strings.TrimSpace(env.ToolName)
	if tool == "" {
		tool = strings.TrimSpace(env.Tool)
	}
	if server == "" || tool == "" {
		return ""
	}
	return "call_mcp_tool:" + server + "/" + tool
}

func grantsOf(run *activeRun) []store.SessionAllowRule {
	if run == nil {
		return nil
	}
	return run.grants
}

func resolveEvalAutopilot(run *activeRun, sess store.Session) bool {
	if ResolveSessionAutopilot(sess.ParamsJSON).Enabled || ResolveSessionGoalMode(sess.ParamsJSON) {
		return true
	}
	return run != nil && (run.autopilot || (run.unattended && sess.ApprovalMode == config.ModeSandboxAuto))
}
