package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/policy"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
)

// ResolveApproval atomically records an approval decision in SQLite, persists session allow rules
// for approve_session when permitted (and optionally promotes the grant to workspace_allow_rules
// when persist == store.PersistWorkspace), wakes the waiting tool run, and emits approval.resolved.
// scope selects the persisted session-allow granularity for approve_session: "" or
// store.ScopeExact persists the exact canonical pattern; store.ScopeSubcommand persists the
// subcommand scope from the live eligibility candidates.
func (m *Manager) ResolveApproval(
	ctx context.Context,
	approvalID string,
	decision store.ApprovalStatus,
	scope string,
	persist string,
) (store.ApprovalView, error) {
	if err := validateApprovalRequest(decision, scope, persist); err != nil {
		return store.ApprovalView{}, err
	}

	current, err := m.store.GetApprovalView(ctx, approvalID)
	if err != nil {
		return store.ApprovalView{}, err
	}
	canApprove, allowPattern, scopes := m.approvalEligibility(current)
	if decision == store.ApprovalApprovedSession && !canApprove {
		return store.ApprovalView{}, ErrApproveSessionNotAllowed
	}
	pattern, level, err := selectAllowRuleScope(decision, scope, allowPattern, scopes)
	if err != nil {
		return store.ApprovalView{}, err
	}
	wsPersistPath, err := m.resolveWorkspacePersistPath(ctx, current.SessionID, decision, persist)
	if err != nil {
		return store.ApprovalView{}, err
	}

	resolvedAt := m.nowFn().UTC()
	resolved, err := m.store.ResolveApproval(ctx, approvalID, decision, resolvedAt)
	if err != nil {
		return store.ApprovalView{}, mapResolveStoreError(err)
	}
	resolved.CanApproveSession = canApprove
	resolved.ApprovalScopes = toStoreScopes(scopes)

	if decision == store.ApprovalApprovedSession && pattern != "" {
		m.persistApprovedRules(ctx, approvalID, resolved.SessionID, wsPersistPath, resolved.ToolName, pattern, level)
	}

	m.mu.Lock()
	delete(m.pendingMeta, approvalID)
	m.mu.Unlock()

	_ = m.broker.Resolve(approvalID, policy.ApprovalOutcome{
		Resolution: storeStatusToPolicyResolution(decision),
		ResolvedAt: resolvedAt,
	})

	payload, _ := json.Marshal(map[string]any{
		"approval_id": resolved.ID,
		"tool_run_id": resolved.ToolRunID,
		"decision":    string(resolved.Decision),
		"resolved_at": FormatTime(resolvedAt),
	})
	m.hub.Publish(resolved.SessionID, Event{
		Type:      "approval.resolved",
		Payload:   payload,
		Timestamp: resolvedAt,
	})
	m.publishApprovalResolvedToParent(ctx, resolved.SessionID, payload, resolvedAt)
	return resolved, nil
}

func (m *Manager) publishApprovalResolvedToParent(ctx context.Context, childSessionID string, payload []byte, resolvedAt time.Time) {
	childSess, err := m.store.GetSession(ctx, childSessionID)
	if err != nil || childSess.ParentSessionID == nil || *childSess.ParentSessionID == "" {
		return
	}
	m.hub.Publish(*childSess.ParentSessionID, Event{
		Type:      "approval.resolved",
		Payload:   payload,
		Timestamp: resolvedAt,
	})
}

// SessionSnapshot captures snapshot_seq BEFORE reading SQLite and live turn state (Spec 02 §1.4).
func (m *Manager) SessionSnapshot(ctx context.Context, sessionID string) (SessionSnapshot, error) {
	snapshotSeq := m.hub.SnapshotSeq(sessionID)
	ringOldestSeq := m.hub.RingOldestSeq(sessionID)

	sess, err := m.store.GetSession(ctx, sessionID)
	if err != nil {
		return SessionSnapshot{}, err
	}
	msgs, partsByMsg, err := m.store.ListMessages(ctx, sessionID)
	if err != nil {
		return SessionSnapshot{}, err
	}
	runs, err := m.store.ListToolRuns(ctx, sessionID)
	if err != nil {
		return SessionSnapshot{}, err
	}
	approvals, err := m.store.ListPendingApprovalsForSubtree(ctx, sessionID)
	if err != nil {
		return SessionSnapshot{}, err
	}
	for i := range approvals {
		canApprove, _, scopes := m.approvalEligibility(approvals[i])
		approvals[i].CanApproveSession = canApprove
		approvals[i].ApprovalScopes = toStoreScopes(scopes)
		approvals[i].PriorApprovals = m.countPriorApprovals(ctx, approvals[i])
	}
	compactions, err := m.store.ListCompactions(ctx, sessionID)
	if err != nil {
		return SessionSnapshot{}, err
	}
	questions, err := m.store.ListPendingUserQuestions(ctx, sessionID)
	if err != nil {
		return SessionSnapshot{}, err
	}
	subagents, err := m.store.ListAgentRuns(ctx, sessionID)
	if err != nil {
		return SessionSnapshot{}, err
	}
	agentEdges, err := m.store.ListAgentEdges(ctx, sessionID)
	if err != nil {
		return SessionSnapshot{}, err
	}
	var planPtr *store.SessionPlan
	if plan, hasPlan, pErr := m.store.GetSessionPlan(ctx, sessionID); pErr != nil {
		return SessionSnapshot{}, pErr
	} else if hasPlan {
		planPtr = &plan
	}

	var live *LiveTurnSnapshot
	m.mu.Lock()
	if run := m.activeRuns[sessionID]; run != nil {
		live = run.snapshot()
	}
	m.mu.Unlock()

	pendingSecrets := m.loadPendingSecretRequests(ctx, sessionID)

	budget := m.probeContextBudget(ctx)
	return SessionSnapshot{
		Session:               sess,
		ActiveWorktreePath:    m.ActiveWorktree(sessionID),
		Messages:              msgs,
		PartsByMessage:        partsByMsg,
		ToolRuns:              runs,
		PendingApprovals:      approvals,
		PendingQuestions:      questions,
		PendingSecretRequests: pendingSecrets,
		Plan:                  planPtr,
		Processes:             m.ListSessionProcesses(sessionID),
		Subagents:             subagents,
		AgentEdges:            agentEdges,
		Compactions:           compactions,
		LiveTurn:              live,
		SnapshotSeq:           snapshotSeq,
		RingOldestSeq:         ringOldestSeq,
		ContextTokens:         sess.LastPromptTokens,
		ContextBudget:         budget,
		ArtifactCount:         m.countSessionArtifacts(ctx, sessionID),
	}, nil
}

func (m *Manager) loadPendingSecretRequests(ctx context.Context, sessionID string) []store.SecretRequest {
	srStore, ok := m.store.(secretRequestStore)
	if !ok {
		return nil
	}
	items, err := srStore.ListPendingSecretRequests(ctx, sessionID)
	if err != nil {
		return nil
	}
	return items
}

func (m *Manager) workspaceLock(workspacePath string) *sync.RWMutex {
	key := filepath.Clean(workspacePath)
	m.mu.Lock()
	defer m.mu.Unlock()
	if mu, ok := m.wsLocks[key]; ok {
		return mu
	}
	mu := &sync.RWMutex{}
	m.wsLocks[key] = mu
	return mu
}

// ReleaseWorkspaceLock removes an idle per-workspace mutex when no remaining session or project references workspacePath.
func (m *Manager) ReleaseWorkspaceLock(workspacePath string) {
	if strings.TrimSpace(workspacePath) == "" {
		return
	}
	key := filepath.Clean(workspacePath)
	m.mu.Lock()
	defer m.mu.Unlock()
	mu, ok := m.wsLocks[key]
	if !ok {
		return
	}
	if mu.TryLock() {
		delete(m.wsLocks, key)
		mu.Unlock()
	}
}

// approvalEligibility returns (canApproveSession, exact allowPattern, scopes) for a
// pending approval card. Scopes are re-derived from the persisted args when the
// live pendingMeta is gone (daemon restart), except for host approval cards which
// fail closed.
func (m *Manager) approvalEligibility(view store.ApprovalView) (bool, string, []policy.ApprovalScope) {
	m.mu.Lock()
	meta, ok := m.pendingMeta[view.ID]
	m.mu.Unlock()
	if ok {
		return meta.canApproveSession, meta.allowPattern, meta.scopes
	}
	if view.GuardRedLine {
		return false, "", nil
	}
	if view.GuardReason != nil && strings.HasPrefix(*view.GuardReason, "[host approval]") {
		// Host approval cards derive their session-allow pattern from the live
		// evaluation (pendingMeta). A restarted daemon cannot reconstruct it, so
		// fail closed instead of persisting a broad tool-level allow rule.
		return false, "", nil
	}
	switch view.ToolName {
	case "edit_file":
		return withExactScope(editFileApprovalEligibility(view.ArgsJSON))
	case "qwg_vault_mount":
		return withExactScope(vaultMountApprovalEligibility(view.ArgsJSON))
	case "run_shell":
		return m.shellApprovalEligibility(view.ArgsJSON)
	case "web_search":
		return withExactScope(true, "web_search")
	case "web_fetch":
		return withExactScope(webFetchApprovalEligibility(view.ArgsJSON))
	case "download_file":
		return withExactScope(downloadApprovalEligibility(view.ArgsJSON))
	case "call_mcp_tool":
		return withExactScope(mcpCallApprovalEligibility(view.ArgsJSON))
	default:
		return withExactScope(true, view.ToolName)
	}
}

func withExactScope(can bool, pattern string) (bool, string, []policy.ApprovalScope) {
	return can, pattern, exactScopesFor(can, pattern)
}

func exactScopesFor(can bool, pattern string) []policy.ApprovalScope {
	if !can || pattern == "" {
		return nil
	}
	return []policy.ApprovalScope{{Level: store.ScopeExact, Pattern: pattern}}
}

// validateApprovalRequest rejects unknown decisions, scopes, and persist targets
// before any store mutation.
func validateApprovalRequest(decision store.ApprovalStatus, scope, persist string) error {
	if decision != store.ApprovalApprovedOnce && decision != store.ApprovalApprovedSession && decision != store.ApprovalDenied {
		return fmt.Errorf("%w: invalid approval decision %q", ErrInvalidTurnInput, decision)
	}
	if scope != "" && scope != store.ScopeExact && scope != store.ScopeSubcommand {
		return fmt.Errorf("%w: invalid approval scope %q", ErrInvalidTurnInput, scope)
	}
	if persist != "" && persist != store.PersistSession && persist != store.PersistWorkspace {
		return fmt.Errorf("%w: invalid approval persist %q", ErrInvalidTurnInput, persist)
	}
	return nil
}

func (m *Manager) resolveWorkspacePersistPath(ctx context.Context, sessionID string, decision store.ApprovalStatus, persist string) (string, error) {
	if decision != store.ApprovalApprovedSession || persist != store.PersistWorkspace {
		return "", nil
	}
	sess, err := m.store.GetSession(ctx, sessionID)
	if err != nil {
		return "", err
	}
	if sess.Origin == store.SessionOriginAutomation {
		return "", fmt.Errorf("%w: workspace-persistent approvals are disabled for automation sessions", ErrInvalidTurnInput)
	}
	wsPath := strings.TrimSpace(sess.WorkspacePath)
	if wsPath == "" {
		return "", fmt.Errorf("%w: workspace_path is required to persist a workspace allow rule", ErrInvalidTurnInput)
	}
	return wsPath, nil
}

func (m *Manager) persistApprovedRules(ctx context.Context, approvalID, sessionID, wsPersistPath, toolName, pattern, level string) {
	if addErr := m.store.AddSessionAllowRule(ctx, store.SessionAllowRule{
		SessionID:  sessionID,
		ToolName:   toolName,
		Pattern:    pattern,
		ScopeLevel: level,
	}); addErr != nil {
		m.logger.Warn("failed to persist session_allow_rule", "approval_id", approvalID, "error", addErr)
	}
	if wsPersistPath == "" {
		return
	}
	if addErr := m.store.AddWorkspaceAllowRule(ctx, store.WorkspaceAllowRule{
		WorkspacePath: wsPersistPath,
		ToolName:      toolName,
		Pattern:       pattern,
		ScopeLevel:    level,
	}); addErr != nil {
		m.logger.Warn("failed to persist workspace_allow_rule", "approval_id", approvalID, "error", addErr)
	}
}

// mapResolveStoreError wraps the store expiry sentinel into the loop-level
// ErrApprovalExpired while passing other errors through unchanged.
func mapResolveStoreError(err error) error {
	if errors.Is(err, store.ErrApprovalExpired) {
		return fmt.Errorf("%w: %w", ErrApprovalExpired, err)
	}
	return err
}

// selectAllowRuleScope picks the persisted pattern and scope level for an
// approve_session decision: the exact canonical pattern by default, or the
// derivable subcommand scope when the request selects it. A non-derivable
// subcommand request fails closed with ErrApproveSessionNotAllowed.
func selectAllowRuleScope(decision store.ApprovalStatus, scope, allowPattern string, scopes []policy.ApprovalScope) (string, string, error) {
	if decision == store.ApprovalApprovedSession && scope == store.ScopeSubcommand {
		sub, ok := findSubcommandScope(scopes)
		if !ok {
			return "", "", ErrApproveSessionNotAllowed
		}
		return sub, store.ScopeSubcommand, nil
	}
	return allowPattern, store.ScopeExact, nil
}

func findSubcommandScope(scopes []policy.ApprovalScope) (string, bool) {
	for _, s := range scopes {
		if s.Level == store.ScopeSubcommand && s.Pattern != "" {
			return s.Pattern, true
		}
	}
	return "", false
}

func toStoreScopes(scopes []policy.ApprovalScope) []store.ApprovalScopeEntry {
	if len(scopes) == 0 {
		return nil
	}
	out := make([]store.ApprovalScopeEntry, 0, len(scopes))
	for _, s := range scopes {
		out = append(out, store.ApprovalScopeEntry{Level: s.Level, Pattern: s.Pattern})
	}
	return out
}

func editFileApprovalEligibility(argsJSON string) (bool, string) {
	editedPath := extractStringArg(argsJSON, "path")
	if tools.IsSensitiveEditPath(editedPath) && editedPath != "" {
		return true, "edit_file:" + editedPath
	}
	return true, "edit_file"
}

func mcpCallApprovalEligibility(argsJSON string) (bool, string) {
	if pat := extractScopedMCPPattern(argsJSON); pat != "" {
		return true, pat
	}
	return false, ""
}

func (m *Manager) shellApprovalEligibility(argsJSON string) (bool, string, []policy.ApprovalScope) {
	cmd := extractStringArg(argsJSON, "command")
	parsed, err := policy.ParseShellCommandWithHome(cmd, m.realHomeDir)
	if err != nil || parsed.RedLineHit != "" || (!parsed.Simple && !parsed.CompoundSimple) || parsed.Canonical == "" {
		return false, "", nil
	}
	scopes := exactScopesFor(true, parsed.Canonical)
	if sub, ok := policy.SubcommandAllowScope(parsed); ok && sub != parsed.Canonical {
		scopes = append(scopes, policy.ApprovalScope{Level: store.ScopeSubcommand, Pattern: sub})
	}
	return true, parsed.Canonical, scopes
}

func (m *Manager) approvalRepeatKey(view store.ApprovalView) string {
	if view.ToolName == "run_shell" {
		cmd := extractStringArg(view.ArgsJSON, "command")
		if parsed, err := policy.ParseShellCommandWithHome(cmd, m.realHomeDir); err == nil && (parsed.Simple || parsed.CompoundSimple) && parsed.Canonical != "" {
			return parsed.Canonical
		}
		return strings.TrimSpace(cmd)
	}
	if _, pat, _ := m.approvalEligibility(view); pat != "" {
		return pat
	}
	return strings.TrimSpace(view.ArgsJSON)
}

func (m *Manager) countPriorApprovals(ctx context.Context, view store.ApprovalView) int {
	key := m.approvalRepeatKey(view)
	if key == "" {
		return 0
	}
	all, err := m.store.ListSessionApprovals(ctx, view.SessionID)
	if err != nil {
		return 0
	}
	count := 0
	for _, a := range all {
		if a.ID == view.ID || a.Decision != store.ApprovalApprovedOnce || a.ToolName != view.ToolName {
			continue
		}
		if m.approvalRepeatKey(a) == key {
			count++
		}
	}
	return count
}

func webFetchApprovalEligibility(argsJSON string) (bool, string) {
	if host := extractApprovalURLHost(argsJSON); host != "" {
		return true, "web_fetch:" + host
	}
	return true, "web_fetch"
}

func downloadApprovalEligibility(argsJSON string) (bool, string) {
	destPath := extractStringArg(argsJSON, "dest_path")
	if tools.IsSensitiveEditPath(destPath) {
		return false, ""
	}
	if host := extractApprovalURLHost(argsJSON); host != "" {
		return true, "download_file:" + host
	}
	return false, ""
}

func extractApprovalURLHost(argsJSON string) string {
	rawURL := strings.TrimSpace(extractStringArg(argsJSON, "url"))
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
}

func vaultMountApprovalEligibility(argsJSON string) (bool, string) {
	targets, err := policy.ExtractVaultMountTargets(argsJSON, "")
	if err != nil || len(targets) > 1 {
		return false, ""
	}
	if len(targets) == 1 {
		return true, "qwg_vault_mount:" + targets[0]
	}
	return true, "qwg_vault_mount"
}

func (m *Manager) probeContextBudget(ctx context.Context) int {
	if m.engine == nil {
		return defaultContextBudget
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	info, err := m.engine.Info(probeCtx)
	if err != nil || info.ContextBudget <= 0 {
		return defaultContextBudget
	}
	return info.ContextBudget
}

func (m *Manager) emitWarning(sessionID, code, message string, details map[string]any) {
	payload, _ := json.Marshal(map[string]any{
		"code":    code,
		"message": message,
		"details": details,
	})
	m.hub.Publish(sessionID, Event{
		Type:      "warning",
		Payload:   payload,
		Timestamp: m.nowFn().UTC(),
	})
}

func storeStatusToPolicyResolution(st store.ApprovalStatus) policy.Resolution {
	switch st {
	case store.ApprovalApprovedOnce:
		return policy.ResolutionApproveOnce
	case store.ApprovalApprovedSession:
		return policy.ResolutionApproveSession
	case store.ApprovalDenied:
		return policy.ResolutionDeny
	case store.ApprovalExpired:
		return policy.ResolutionExpired
	default:
		return policy.ResolutionUnknown
	}
}

func extractStringArg(argsJSON, key string) string {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(argsJSON), &parsed); err != nil {
		return ""
	}
	val, _ := parsed[key].(string)
	return val
}

func stringValue(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) == 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && (s[end]&0xC0) == 0x80 {
		end--
	}
	return s[:end]
}

// SamplingParams captures optional sampling and reasoning overrides for a session or single turn.
type SamplingParams struct {
	Temperature       *float64 `json:"temperature,omitempty"`
	TopP              *float64 `json:"top_p,omitempty"`
	TopK              *int     `json:"top_k,omitempty"`
	RepetitionPenalty *float64 `json:"repetition_penalty,omitempty"`
	ReasoningEffort   string   `json:"reasoning_effort,omitempty"`
}

// ParseSessionSamplingParams decodes sessions.params_json into optional sampling and reasoning overrides.
func ParseSessionSamplingParams(raw string) SamplingParams {
	if raw == "" {
		return SamplingParams{}
	}
	var parsed SamplingParams
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return SamplingParams{}
	}
	return parsed
}

// ParseSessionParams decodes sessions.params_json into optional temperature and reasoning_effort overrides.
func ParseSessionParams(raw string) (temperature *float64, reasoningEffort string) {
	p := ParseSessionSamplingParams(raw)
	return p.Temperature, p.ReasoningEffort
}
