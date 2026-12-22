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
// for approve_session when permitted, wakes the waiting tool run, and emits approval.resolved.
func (m *Manager) ResolveApproval(
	ctx context.Context,
	approvalID string,
	decision store.ApprovalStatus,
) (store.ApprovalView, error) {
	if decision != store.ApprovalApprovedOnce && decision != store.ApprovalApprovedSession && decision != store.ApprovalDenied {
		return store.ApprovalView{}, fmt.Errorf("%w: invalid approval decision %q", ErrInvalidTurnInput, decision)
	}

	current, err := m.store.GetApprovalView(ctx, approvalID)
	if err != nil {
		return store.ApprovalView{}, err
	}
	canApprove, allowPattern := m.approvalEligibility(current)
	if decision == store.ApprovalApprovedSession && !canApprove {
		return store.ApprovalView{}, ErrApproveSessionNotAllowed
	}

	resolvedAt := m.nowFn().UTC()
	resolved, err := m.store.ResolveApproval(ctx, approvalID, decision, resolvedAt)
	if err != nil {
		if errors.Is(err, store.ErrApprovalExpired) {
			return store.ApprovalView{}, fmt.Errorf("%w: %w", ErrApprovalExpired, err)
		}
		return store.ApprovalView{}, err
	}
	resolved.CanApproveSession = canApprove

	if decision == store.ApprovalApprovedSession && allowPattern != "" {
		if addErr := m.store.AddSessionAllowRule(ctx, store.SessionAllowRule{
			SessionID: resolved.SessionID,
			ToolName:  resolved.ToolName,
			Pattern:   allowPattern,
		}); addErr != nil {
			m.logger.Warn("failed to persist session_allow_rule", "approval_id", approvalID, "error", addErr)
		}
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
		canApprove, _ := m.approvalEligibility(approvals[i])
		approvals[i].CanApproveSession = canApprove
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

func (m *Manager) approvalEligibility(view store.ApprovalView) (bool, string) {
	m.mu.Lock()
	meta, ok := m.pendingMeta[view.ID]
	m.mu.Unlock()
	if ok {
		return meta.canApproveSession, meta.allowPattern
	}
	if view.GuardRedLine {
		return false, ""
	}
	if view.GuardReason != nil && strings.HasPrefix(*view.GuardReason, "[host approval]") {
		// Host approval cards derive their session-allow pattern from the live
		// evaluation (pendingMeta). A restarted daemon cannot reconstruct it, so
		// fail closed instead of persisting a broad tool-level allow rule.
		return false, ""
	}
	switch view.ToolName {
	case "edit_file":
		return editFileApprovalEligibility(view.ArgsJSON)
	case "qwg_vault_mount":
		return vaultMountApprovalEligibility(view.ArgsJSON)
	case "run_shell":
		return m.shellApprovalEligibility(view.ArgsJSON)
	case "web_search":
		return true, "web_search"
	case "web_fetch":
		return webFetchApprovalEligibility(view.ArgsJSON)
	case "download_file":
		return downloadApprovalEligibility(view.ArgsJSON)
	case "call_mcp_tool":
		return mcpCallApprovalEligibility(view.ArgsJSON)
	default:
		return true, view.ToolName
	}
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

func (m *Manager) shellApprovalEligibility(argsJSON string) (bool, string) {
	cmd := extractStringArg(argsJSON, "command")
	parsed, err := policy.ParseShellCommandWithHome(cmd, m.realHomeDir)
	if err != nil || parsed.RedLineHit != "" || !parsed.Simple {
		return false, ""
	}
	return true, parsed.Canonical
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
