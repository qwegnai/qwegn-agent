package loop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

const (
	// MinAutopilotMaxSteps is the lower bound for per-session autopilot_max_steps overrides.
	MinAutopilotMaxSteps = 10

	defaultAutopilotMaxCompactions    = 3
	defaultAutopilotMaxVerifyNudges   = 2
	defaultGoalMaxContinuations       = 4
	defaultAutopilotSuperviseInterval = 5
	defaultAutopilotMaxIdenticalFails = 2
	maxAutopilotTailEntries           = 12
	maxAutopilotTailBytes             = 4096
	defaultPlanStaleThreshold         = 3 // tool steps without update_plan before nudging
	defaultMaxPlanNudges              = 2 // cap on stale-plan nudges per turn
)

// AutopilotConfig captures resolved per-session Supervised Autopilot budgets and flags.
// Autonomous execution is unbounded in turns and wall-clock time: the agent keeps
// iterating until the goal is complete or the tool-error circuit breaker pauses the turn.
type AutopilotConfig struct {
	Enabled           bool
	MaxSteps          int
	MaxCompactions    int
	MaxVerifyNudges   int
	SuperviseInterval int
	MaxIdenticalFails int
}

// ResolveSessionAutopilot decodes and bounds Autopilot parameters from sessions.params_json.
func ResolveSessionAutopilot(paramsJSON string) AutopilotConfig {
	cfg := AutopilotConfig{
		MaxCompactions:    defaultAutopilotMaxCompactions,
		MaxVerifyNudges:   defaultAutopilotMaxVerifyNudges,
		SuperviseInterval: defaultAutopilotSuperviseInterval,
		MaxIdenticalFails: defaultAutopilotMaxIdenticalFails,
	}
	if strings.TrimSpace(paramsJSON) == "" {
		return cfg
	}
	var parsed struct {
		Autopilot         bool `json:"autopilot"`
		AutopilotMaxSteps *int `json:"autopilot_max_steps"`
	}
	if err := json.Unmarshal([]byte(paramsJSON), &parsed); err != nil {
		return cfg
	}
	cfg.Enabled = parsed.Autopilot
	// 0 (default) means unbounded: the turn ends only on goal completion or the
	// repeated-tool-error circuit breaker. Explicit positive caps stay floor-clamped.
	if parsed.AutopilotMaxSteps != nil && *parsed.AutopilotMaxSteps > 0 {
		cfg.MaxSteps = max(*parsed.AutopilotMaxSteps, MinAutopilotMaxSteps)
	}
	return cfg
}

// ResolveEffectiveMaxSteps returns the session's optional step cap (0 = unbounded).
func ResolveEffectiveMaxSteps(paramsJSON string, settings config.Settings) int {
	if ap := ResolveSessionAutopilot(paramsJSON); ap.Enabled || ResolveSessionGoalMode(paramsJSON) {
		return ap.MaxSteps
	}
	return settings.Ergonomic.MaxStepsPerTurn
}

// ResolveSessionPlanMode returns whether read-only Plan Mode is enabled in params_json.
func ResolveSessionPlanMode(paramsJSON string) bool {
	return decodeSessionBoolParam(paramsJSON, "plan_mode")
}

// ResolveSessionGoalMode returns whether iterative Goal Mode is enabled in params_json.
func ResolveSessionGoalMode(paramsJSON string) bool {
	return decodeSessionBoolParam(paramsJSON, "goal_mode")
}

func decodeSessionBoolParam(paramsJSON, key string) bool {
	if strings.TrimSpace(paramsJSON) == "" {
		return false
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(paramsJSON), &m); err != nil {
		return false
	}
	raw, ok := m[key]
	if !ok {
		return false
	}
	var val bool
	return json.Unmarshal(raw, &val) == nil && val
}

type superviseEngine interface {
	Supervise(ctx context.Context, req engine.SuperviseRequest) (engine.SuperviseResponse, error)
}

type autopilotToolOutcome struct {
	toolName    string
	argsSummary string
	argsHash    string
	isErr       bool
	exitCode    *int
	errorCode   string
	excerpt     string
}

type autopilotState struct {
	mu                 sync.Mutex
	cfg                AutopilotConfig
	goalMode           bool
	goalNudges         int
	startedAt          time.Time
	lastOutputAt       time.Time
	hasEdits           bool
	verifiedAfterEdit  bool
	verifyNudges       int
	compactions        int
	lastFailSig        string
	identicalFailCount int
	identicalFailDesc  string
	consecutiveAlerts  int
	consecErrorSteps   int
	consecAnomalySteps int
	lastExitCode       *int
	stepHadError       bool
	tail               []string
	pendingNudges      []string
	planStaleSteps     int  // consecutive tool steps since the last update_plan call
	planNudges         int  // stale-plan nudges pushed this turn
	planAbsent         bool // session plan confirmed absent (skip stale checks)
}

func newAutopilotState(cfg AutopilotConfig, now time.Time) *autopilotState {
	if !cfg.Enabled {
		return nil
	}
	return &autopilotState{
		cfg:          cfg,
		startedAt:    now,
		lastOutputAt: now,
	}
}

func (s *autopilotState) recordAssistantAnomaly(now time.Time, kind, detail string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastOutputAt = now
	s.consecAnomalySteps++
	entry := fmt.Sprintf("[assistant:%s] %s", kind, trimTailSnippet(detail, 180))
	s.tail = append(s.tail, entry)
	if len(s.tail) > maxAutopilotTailEntries {
		s.tail = s.tail[len(s.tail)-maxAutopilotTailEntries:]
	}
}

func (s *autopilotState) clearAssistantAnomalyStreak() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.consecAnomalySteps = 0
	s.mu.Unlock()
}

func (s *autopilotState) recordToolOutcome(now time.Time, out autopilotToolOutcome) (bool, string) {
	if s == nil {
		return false, ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.lastOutputAt = now
	if out.exitCode != nil {
		ec := *out.exitCode
		s.lastExitCode = &ec
	}
	entry := formatAutopilotTailEntry(out)
	s.tail = append(s.tail, entry)
	if len(s.tail) > maxAutopilotTailEntries {
		s.tail = s.tail[len(s.tail)-maxAutopilotTailEntries:]
	}

	if !out.isErr {
		s.recordSucceededToolLocked(out)
		return false, ""
	}
	return s.recordFailedToolLocked(out)
}

func formatAutopilotTailEntry(out autopilotToolOutcome) string {
	statusTag := "ok"
	if out.isErr {
		statusTag = "err"
	}
	if out.exitCode != nil && *out.exitCode != 0 {
		statusTag = fmt.Sprintf("err:exit=%d", *out.exitCode)
	}
	summary := strings.TrimSpace(out.argsSummary)
	if summary == "" {
		summary = trimTailSnippet(out.excerpt, 140)
	}
	entry := fmt.Sprintf("[%s:%s] %s", out.toolName, statusTag, summary)
	if out.isErr && out.excerpt != "" && summary != out.excerpt {
		entry += " -> " + trimTailSnippet(out.excerpt, 180)
	}
	return entry
}

func (s *autopilotState) recordSucceededToolLocked(out autopilotToolOutcome) {
	s.lastFailSig = ""
	s.identicalFailCount = 0
	if out.toolName == "edit_file" {
		s.hasEdits = true
		s.verifiedAfterEdit = false
	} else if out.toolName == "run_shell" && (out.exitCode == nil || *out.exitCode == 0) {
		s.verifiedAfterEdit = true
	}
}

func (s *autopilotState) recordFailedToolLocked(out autopilotToolOutcome) (bool, string) {
	s.stepHadError = true
	exitVal := -1
	if out.exitCode != nil {
		exitVal = *out.exitCode
	}
	sig := fmt.Sprintf("%s|%s|%s|%d", out.toolName, out.argsHash, out.errorCode, exitVal)
	if sig == s.lastFailSig {
		s.identicalFailCount++
	} else {
		s.lastFailSig = sig
		s.identicalFailCount = 1
	}
	if s.identicalFailCount >= s.cfg.MaxIdenticalFails {
		label := out.toolName
		if out.argsSummary != "" {
			label = fmt.Sprintf("%s (%s)", out.toolName, out.argsSummary)
		}
		s.identicalFailDesc = fmt.Sprintf("Autopilot paused after %s failed %d times identically.", label, s.identicalFailCount)
		return true, s.identicalFailDesc
	}
	return false, ""
}

func (s *autopilotState) takeIdenticalFailDetail() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.identicalFailDesc
}

func (s *autopilotState) peekNudges() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pendingNudges) == 0 {
		return nil
	}
	out := make([]string, len(s.pendingNudges))
	copy(out, s.pendingNudges)
	return out
}

func (s *autopilotState) clearNudges() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.pendingNudges = nil
	s.mu.Unlock()
}

func (s *autopilotState) pushNudge(msg string) {
	if s == nil || strings.TrimSpace(msg) == "" {
		return
	}
	s.mu.Lock()
	s.pendingNudges = append(s.pendingNudges, msg)
	s.mu.Unlock()
}

func (s *autopilotState) tailOutputLocked() string {
	joined := strings.Join(s.tail, "\n")
	if len(joined) <= maxAutopilotTailBytes {
		return joined
	}
	start := len(joined) - maxAutopilotTailBytes
	for start < len(joined) && !utf8.RuneStart(joined[start]) {
		start++
	}
	return joined[start:]
}

func (s *autopilotState) needsVerification(mode config.ApprovalMode, step, maxSteps int) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.Enabled &&
		s.hasEdits &&
		!s.verifiedAfterEdit &&
		s.verifyNudges < s.cfg.MaxVerifyNudges &&
		mode != config.ModeReadOnly
}

func autopilotSystemPromptSection() string {
	return `<autopilot_protocol>
You are running in Supervised Autopilot mode inside a workspace-jailed macOS sandbox:
- Work autonomously end-to-end until the user's goal is complete and verified. There is no turn or time limit: keep iterating with as many tool calls and steps as the task requires, and never stop early or defer work because of perceived budget constraints.
- Always run the repository's build, lint, or test checks (or inspect your output directly) after editing files and before reporting completion.
- Never repeat an identical failing tool call or command without inspecting the root cause and changing your approach.
- Only interrupt to seek user input via ask_user when tools keep failing sequentially (repeated identical failures you cannot resolve) or when genuinely blocked by ambiguous requirements or an explicit user decision.
- All Seatbelt sandbox boundaries and qwg_guard safety rules remain strictly enforced.
</autopilot_protocol>`
}

func planModeSystemPromptSection() string {
	return `<plan_mode_protocol>
You are in read-only Plan Mode (Architect / Planner persona):
- Do NOT modify project workspace files, create git worktrees, or change git/process/remote state.
- Writing plans, design docs, and diagrams to @artifacts/<file> (and temporary notes to @scratch/<file>) via edit_file IS permitted and expected so the user can review them in the Artifacts panel.
- Read-only inspection IS permitted: read_file, search_files, qwg_vault_*, non-mutating run_shell inspection commands (e.g., git status/log/diff, ls, rg, grep, cat), and read-only MCP queries.
- Any mutating workspace edit, write redirection, or state-changing command is blocked until the user approves execution.
- Clarify genuine design forks with ask_user if needed, then record a clear ordered checklist using update_plan.
- Summarize the plan, impacted files, and verification steps concisely and link the saved @artifacts/<file> path so the user can open it and approve execution.
</plan_mode_protocol>`
}

func goalModeSystemPromptSection() string {
	return `<goal_protocol>
You are running in iterative Goal Mode:
- First decompose the objective into clear, verifiable checklist steps using update_plan (include a final verification step).
- As you progress, update statuses immediately via update_plan: mark each step done the moment it completes and the next one in_progress before starting it; never batch updates until the end of the turn (use blocked if stuck).
- Iterate as long as needed — there is no turn or time limit — until every checklist item is done and workspace edits pass build/lint/test verification.
- Escalate via ask_user only if tools keep failing sequentially or you are genuinely blocked.
</goal_protocol>`
}

func refreshStepLimits(run *activeRun, settings config.Settings, explicitMaxSteps, currentMaxSteps int) (int, int) {
	steps, maxErrs := resolveTurnLimits(settings, explicitMaxSteps)
	if explicitMaxSteps <= 0 && (run == nil || run.ap == nil || !run.ap.cfg.Enabled) {
		return steps, maxErrs
	}
	if currentMaxSteps > 0 {
		return currentMaxSteps, maxErrs
	}
	return steps, maxErrs
}

// resolveTurnLimits resolves the optional step cap (<= 0 means unbounded) and the
// repeated-tool-error circuit breaker threshold for a turn.
func resolveTurnLimits(settings config.Settings, maxSteps int) (steps, maxErrs int) {
	steps = maxSteps
	if steps <= 0 {
		steps = settings.Ergonomic.MaxStepsPerTurn
	}
	maxErrs = settings.Ergonomic.MaxConsecutiveToolErrors
	if maxErrs <= 0 {
		maxErrs = config.DefaultMaxConsecutiveToolErrors
	}
	return steps, maxErrs
}

func (m *Manager) initTurnLimitsAndAutopilot(
	run *activeRun,
	sess store.Session,
	settings config.Settings,
	explicitMaxSteps int,
) (maxSteps, maxConsecErrors int) {
	maxSteps, maxConsecErrors = resolveTurnLimits(settings, explicitMaxSteps)
	if run == nil || run.subagentDepth > 0 {
		return maxSteps, maxConsecErrors
	}
	cfg := ResolveSessionAutopilot(sess.ParamsJSON)
	goalMode := ResolveSessionGoalMode(sess.ParamsJSON)
	if !cfg.Enabled && !goalMode && !run.autopilot {
		return maxSteps, maxConsecErrors
	}
	cfg.Enabled = true
	if explicitMaxSteps <= 0 && !run.unattended {
		maxSteps = cfg.MaxSteps
	}
	run.ap = newAutopilotState(cfg, m.nowFn().UTC())
	if run.ap != nil {
		run.ap.goalMode = goalMode
	}
	return maxSteps, maxConsecErrors
}

func (m *Manager) maybeContinueAutopilotVerification(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	step, maxSteps int,
) bool {
	if run == nil || run.ap == nil {
		return false
	}
	if m.maybeContinueGoalPlan(ctx, run, sess, step, maxSteps) {
		return true
	}
	if !run.ap.needsVerification(sess.ApprovalMode, step, maxSteps) {
		return false
	}
	run.ap.mu.Lock()
	run.ap.verifyNudges++
	nudgeNum := run.ap.verifyNudges
	maxNudges := run.ap.cfg.MaxVerifyNudges
	run.ap.mu.Unlock()

	msg := fmt.Sprintf("Autopilot continuing to verify edits (%d/%d).", nudgeNum, maxNudges)
	m.emitWarning(sess.ID, "AUTOPILOT_VERIFY_CONTINUE", msg, map[string]any{
		"step":       step,
		"max_steps":  maxSteps,
		"verify_try": nudgeNum,
	})
	run.ap.pushNudge("[Autopilot verification check] You modified workspace files without a passing build, lint, or test verification since the last edit. Run the appropriate verification command now, fix any failures, and report the verified result.")
	return true
}

func (m *Manager) maybeContinueGoalPlan(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	step, maxSteps int,
) bool {
	if !run.ap.goalMode || run.ap.goalNudges >= defaultGoalMaxContinuations || sess.ApprovalMode == config.ModeReadOnly {
		return false
	}
	plan, hasPlan, err := m.store.GetSessionPlan(ctx, sess.ID)
	if err != nil || !hasPlan || len(plan.Items) == 0 {
		return false
	}
	openTitles, blocked := collectOpenPlanTitles(plan.Items)
	if len(openTitles) == 0 || blocked > 0 {
		return false
	}
	run.ap.mu.Lock()
	run.ap.goalNudges++
	tryNum := run.ap.goalNudges
	run.ap.mu.Unlock()
	nextList := strings.Join(openTitles[:min(3, len(openTitles))], "; ")
	msg := fmt.Sprintf("Goal continuing with %d remaining plan item(s) (%d/%d).", len(openTitles), tryNum, defaultGoalMaxContinuations)
	m.emitWarning(sess.ID, "AUTOPILOT_GOAL_CONTINUE", msg, map[string]any{
		"step":      step,
		"remaining": len(openTitles),
		"goal_try":  tryNum,
	})
	run.ap.pushNudge("[Goal continuation] Remaining checklist items: " + nextList + ". Continue executing the next pending item, update statuses via update_plan, and verify before finishing.")
	return true
}

func collectOpenPlanTitles(items []store.PlanItem) ([]string, int) {
	var openTitles []string
	blocked := 0
	for _, it := range items {
		switch it.Status {
		case store.PlanItemPending, store.PlanItemInProgress:
			openTitles = append(openTitles, it.Title)
		case store.PlanItemBlocked:
			blocked++
		case store.PlanItemDone:
		}
	}
	return openTitles, blocked
}

// maybeNudgeStalePlan pushes an ephemeral nudge when the model keeps working
// through tool steps without calling update_plan while checklist items remain
// open, so the Session Plan panel never lags behind actual progress. The nudge
// is capped per turn and skipped entirely once a plan is known to be absent.
func (m *Manager) maybeNudgeStalePlan(ctx context.Context, run *activeRun, sess store.Session, planUpdated bool) {
	if run == nil || run.ap == nil {
		return
	}
	run.ap.mu.Lock()
	if planUpdated {
		run.ap.planStaleSteps = 0
		run.ap.planAbsent = false
	} else {
		run.ap.planStaleSteps++
	}
	shouldCheck := !planUpdated &&
		run.ap.planStaleSteps >= defaultPlanStaleThreshold &&
		run.ap.planNudges < defaultMaxPlanNudges &&
		!run.ap.planAbsent
	run.ap.mu.Unlock()
	if !shouldCheck {
		return
	}
	plan, hasPlan, err := m.store.GetSessionPlan(ctx, sess.ID)
	if err != nil {
		return
	}
	if !hasPlan || len(plan.Items) == 0 {
		run.ap.mu.Lock()
		run.ap.planAbsent = true
		run.ap.mu.Unlock()
		return
	}
	openTitles, blocked := collectOpenPlanTitles(plan.Items)
	if len(openTitles) == 0 || blocked > 0 {
		return
	}
	run.ap.mu.Lock()
	run.ap.planNudges++
	run.ap.mu.Unlock()
	nextList := strings.Join(openTitles[:min(3, len(openTitles))], "; ")
	run.ap.pushNudge("[Plan status] You have completed tool work for several steps without updating the checklist. If any checklist items are finished, call update_plan now to mark them done (and the next item in_progress) before proceeding. Open items: " + nextList)
}

func (m *Manager) runAutopilotPostStepChecks(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	step, maxSteps, budget int,
	compacted bool,
	lastUsage *engine.ChatUsage,
) bool {
	ap := run.ap
	if ap == nil || !ap.cfg.Enabled {
		return false
	}

	if m.checkAutopilotCompactionLimit(run, sess.ID, step, maxSteps, budget, compacted, lastUsage) {
		return true
	}

	secsSinceOut, tailOut, consecAlerts, ok := m.prepareSupervisePayload(ap, step)
	if !ok {
		return false
	}
	sup, ok := m.engine.(superviseEngine)
	if !ok {
		return false
	}
	// Never pass foreground tool ExitCode to /v1/cognitive/supervise: that field triggers
	// a background-process-exited factOverride (escalate on any non-zero exit) before the
	// semantic loop/drift classifier runs. Tool exit codes stay visible in TailOutput instead.
	resp, err := sup.Supervise(ctx, engine.SuperviseRequest{
		TaskID:             run.turnID,
		ExitCode:           nil,
		SecondsSinceOutput: secsSinceOut,
		TailOutput:         tailOut,
		ConsecutiveAlerts:  consecAlerts,
	})
	if err != nil {
		m.logger.Warn("autopilot supervise check unavailable", "session_id", sess.ID, "error", err)
		return false
	}
	return m.handleSuperviseVerdict(run, sess.ID, resp, consecAlerts, step, maxSteps, budget, lastUsage)
}

func (m *Manager) checkAutopilotCompactionLimit(
	run *activeRun,
	sessionID string,
	step, maxSteps, budget int,
	compacted bool,
	lastUsage *engine.ChatUsage,
) bool {
	if !compacted {
		return false
	}
	ap := run.ap
	ap.mu.Lock()
	ap.compactions++
	compCount := ap.compactions
	maxComp := ap.cfg.MaxCompactions
	ap.mu.Unlock()
	if compCount < maxComp {
		return false
	}
	detail := fmt.Sprintf("Autopilot paused after %d context compactions to prevent context drift.", compCount)
	m.emitWarning(sessionID, "AUTOPILOT_BUDGET_COMPACTIONS", detail, map[string]any{
		"compactions":     compCount,
		"max_compactions": maxComp,
	})
	m.finishPausedWithDetail(run, store.PauseReasonMaxSteps, "autopilot_compaction_limit", detail, step, maxSteps, budget, lastUsage)
	return true
}

func (m *Manager) prepareSupervisePayload(ap *autopilotState, step int) (float64, string, int, bool) {
	ap.mu.Lock()
	defer ap.mu.Unlock()
	if ap.stepHadError {
		ap.consecErrorSteps++
	} else {
		ap.consecErrorSteps = 0
		if ap.consecAnomalySteps == 0 {
			ap.consecutiveAlerts = 0
		}
	}
	shouldSupervise := ap.consecErrorSteps >= 2 || ap.consecAnomalySteps >= 2 || (ap.cfg.SuperviseInterval > 0 && step%ap.cfg.SuperviseInterval == 0)
	ap.stepHadError = false
	if !shouldSupervise {
		return 0, "", 0, false
	}
	secsSinceOut := max(0.0, m.nowFn().UTC().Sub(ap.lastOutputAt).Seconds())
	return secsSinceOut, ap.tailOutputLocked(), ap.consecutiveAlerts, true
}

func (m *Manager) handleSuperviseVerdict(
	run *activeRun,
	sessionID string,
	resp engine.SuperviseResponse,
	consecAlerts, step, maxSteps, budget int,
	lastUsage *engine.ChatUsage,
) bool {
	ap := run.ap
	verdict := strings.ToLower(strings.TrimSpace(resp.Verdict))
	isLoop := resp.IsLooping != nil && *resp.IsLooping
	isDrift := resp.GoalDrift != nil && *resp.GoalDrift
	reason := strings.TrimSpace(resp.Reason)

	if verdict != "alert" && verdict != "escalate" && !isLoop && !isDrift {
		ap.mu.Lock()
		ap.consecutiveAlerts = 0
		ap.mu.Unlock()
		return false
	}

	nextAlerts := max(resp.NextConsecutiveAlerts, consecAlerts+1)
	ap.mu.Lock()
	ap.consecutiveAlerts = nextAlerts
	ap.mu.Unlock()

	if nextAlerts >= 2 {
		if reason == "" {
			reason = "Decision sidecar detected sustained looping or goal drift."
		}
		detail := "Autopilot paused by supervisor: " + reason
		m.emitWarning(sessionID, "AUTOPILOT_ESCALATED", detail, map[string]any{
			"verdict":            verdict,
			"confidence":         resp.Confidence,
			"consecutive_alerts": nextAlerts,
			"is_looping":         isLoop,
			"goal_drift":         isDrift,
		})
		m.finishPausedWithDetail(run, store.PauseReasonRepeatedToolErrors, "autopilot_escalated", detail, step, maxSteps, budget, lastUsage)
		return true
	}

	if reason == "" {
		reason = "Supervisor flagged stalled or repetitive progress."
	}
	m.emitWarning(sessionID, "AUTOPILOT_SUPERVISOR_ALERT", reason, map[string]any{
		"confidence":         resp.Confidence,
		"consecutive_alerts": nextAlerts,
	})
	if isDrift && !isLoop {
		ap.pushNudge("[Autopilot supervisor alert] " + reason + " Stop tangential exploration and re-align with the user's original request and open update_plan items. Immediately invoke the next direct tool call toward the goal or escalate via ask_user.")
	} else {
		ap.pushNudge("[Autopilot supervisor alert] " + reason + " Treat your last failing assumption or repeated action as falsified: do not repeat or slightly vary it. Verify the contradicted assumption with a read or check tool, pivot to a distinct fix mechanism, or escalate via ask_user.")
	}
	return false
}

func (m *Manager) finishPausedWithDetail(
	run *activeRun,
	pauseReason store.PauseReason,
	finishReason, pauseDetail string,
	stepCount, maxSteps, budget int,
	usage *engine.ChatUsage,
) {
	bgCtx := context.Background()
	_ = m.store.UpdateSessionStatus(bgCtx, run.sessionID, store.SessionPaused, pauseReason, nil)
	m.releaseActiveRunMapping(run)
	lastPrompt := 0
	if sess, err := m.store.GetSession(bgCtx, run.sessionID); err == nil {
		lastPrompt = sess.LastPromptTokens
	}

	pauseStr := string(pauseReason)
	statusPayload, _ := json.Marshal(map[string]any{
		"status":             string(store.SessionPaused),
		"pause_reason":       &pauseStr,
		"pause_detail":       pauseDetail,
		"step_count":         stepCount,
		"max_steps":          maxSteps,
		"last_prompt_tokens": lastPrompt,
		"context_budget":     budget,
	})
	m.hub.Publish(run.sessionID, Event{
		Type:      "session.status",
		Payload:   statusPayload,
		Timestamp: m.nowFn().UTC(),
	})

	compPayload, _ := json.Marshal(map[string]any{
		"turn_id":       run.turnID,
		"finish_reason": finishReason,
		"pause_detail":  pauseDetail,
		"step_count":    stepCount,
		"usage":         usage,
	})
	m.hub.Publish(run.sessionID, Event{
		TurnID:    run.turnID,
		Type:      "turn.completed",
		Payload:   compPayload,
		Timestamp: m.nowFn().UTC(),
	})
}

func (m *Manager) recordAutopilotToolOutcome(
	run *activeRun,
	tc engine.ToolCall,
	exitCode *int,
	errorCode string,
	isErr bool,
	excerpt string,
) {
	if run == nil || run.ap == nil {
		return
	}
	normArgs := strings.TrimSpace(tc.Function.Arguments)
	sum := sha256.Sum256([]byte(normArgs))
	summary := summarizeToolArgs(tc.Function.Name, tc.Function.Arguments)
	tripped, desc := run.ap.recordToolOutcome(m.nowFn().UTC(), autopilotToolOutcome{
		toolName:    tc.Function.Name,
		argsSummary: summary,
		argsHash:    hex.EncodeToString(sum[:8]),
		isErr:       isErr,
		exitCode:    exitCode,
		errorCode:   errorCode,
		excerpt:     excerpt,
	})
	if tripped {
		m.emitWarning(run.sessionID, "AUTOPILOT_IDENTICAL_FAILURE", desc, map[string]any{
			"tool_name":  tc.Function.Name,
			"error_code": errorCode,
		})
	}
}

func summarizeToolArgs(toolName, argsJSON string) string {
	switch toolName {
	case "run_shell":
		return trimTailSnippet(extractStringArg(argsJSON, "command"), 80)
	case "edit_file":
		return trimTailSnippet(extractStringArg(argsJSON, "path"), 80)
	case "download_file":
		return trimTailSnippet(extractStringArg(argsJSON, "dest_path"), 80)
	default:
		if p := extractStringArg(argsJSON, "path"); p != "" {
			return trimTailSnippet(p, 80)
		}
		return trimTailSnippet(strings.TrimSpace(argsJSON), 60)
	}
}

func trimTailSnippet(s string, maxChars int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if maxChars <= 0 || len(s) <= maxChars {
		return s
	}
	cut := maxChars
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
