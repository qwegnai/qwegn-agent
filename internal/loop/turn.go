package loop

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
)

const (
	toolOutputThrottleInterval    = 50 * time.Millisecond // <= 20 Hz
	toolOutputMaxChunkBytes       = 4096
	defaultAgentMaxTokens         = 16384
	minAgentMaxTokens             = 256
	maxLoopAbortRetries           = 2
	maxLengthContinuationRetries  = 2
	loopRetryMinTemperature       = 0.6
	loopRetryMinRepetitionPenalty = 1.12
	highReasoningAnomalyThreshold = 8000
	defaultAgentSystemPrompt      = "You are Qwegn Agent, an autonomous local engineering assistant operating inside a workspace-jailed macOS sandbox."
)

type assembledAssistant struct {
	reasoning         string
	content           string
	toolCalls         []engine.ToolCall
	finishReason      string
	usage             *engine.ChatUsage
	requestID         string
	steerCount        int
	skillNoticeSeq    uint64
	skillNoticeSkills []config.SkillEntry
}

func (m *Manager) executeTurn(turnCtx context.Context, run *activeRun, userGoal string, maxSteps int) {
	defer m.cleanupActiveRun(run)

	settings := m.settings.Get()
	budget := m.probeContextBudget(turnCtx)
	initSess, err := m.store.GetSession(turnCtx, run.sessionID)
	if err != nil {
		m.finishError(run, "STORE_ERROR", err.Error(), false, 1, max(maxSteps, 1), budget)
		return
	}
	explicitMaxSteps := maxSteps
	maxSteps, _ = m.initTurnLimitsAndAutopilot(run, initSess, settings, explicitMaxSteps)
	var maxConsecErrors int
	consecToolErrors := 0
	emptyRetries := 0
	loopRetries := 0
	lengthRetries := 0
	var lastUsage *engine.ChatUsage

	for step := 1; ; step++ {
		if turnCtx.Err() != nil {
			m.finishStopped(run, budget, step, maxSteps)
			return
		}
		settings = m.settings.Get()
		maxSteps, maxConsecErrors = refreshStepLimits(run, settings, explicitMaxSteps, maxSteps)
		// maxSteps <= 0 means unbounded: an autonomous turn runs until the goal is
		// complete or the repeated-tool-error circuit breaker pauses it.
		if maxSteps > 0 && step > maxSteps {
			m.finishCompleted(run, store.SessionPaused, store.PauseReasonMaxSteps, "max_steps", maxSteps, maxSteps, budget, lastUsage)
			return
		}
		resetRunStep(run, step)
		m.emitSubagentStepProgress(run, step, maxSteps)

		sess, ok := m.loadStepSession(turnCtx, run, initSess, step, maxSteps, budget)
		if !ok {
			return
		}
		m.emitSessionStatus(sess.ID, store.SessionRunning, store.PauseReasonNone, step, maxSteps, sess.LastPromptTokens, budget)

		assembled, action := m.attemptLLMStep(turnCtx, run, sess, settings, budget, step, maxSteps, &lastUsage, &emptyRetries, &loopRetries)
		switch action {
		case stepActionRetry:
			continue
		case stepActionDone:
			return
		}

		assistantMsg, err := m.persistAssistantMessage(turnCtx, run, sess.ID, assembled)
		if err != nil {
			m.finishError(run, "STORE_ERROR", err.Error(), false, step, maxSteps, budget)
			return
		}
		if !m.advanceAfterAssistantMessage(turnCtx, run, sess, assistantMsg.ID, userGoal, step, maxSteps, budget, maxConsecErrors, assembled, &consecToolErrors, &lengthRetries, lastUsage) {
			return
		}
	}
}

const (
	stepActionProceed = iota // persist the assistant message and advance
	stepActionRetry          // retry the step (empty-assistant / loop abort)
	stepActionDone           // the turn finished; caller returns
)

// attemptLLMStep runs one LLM step with overflow retry and post-step
// bookkeeping, reporting whether the caller should proceed, retry, or stop.
func (m *Manager) attemptLLMStep(turnCtx context.Context, run *activeRun, sess store.Session, settings config.Settings, budget, step, maxSteps int, lastUsage **engine.ChatUsage, emptyRetries, loopRetries *int) (assembledAssistant, int) {
	assembled, err := m.runLLMStepWithOverflowRetry(turnCtx, run, sess, settings, budget)
	if err != nil {
		if loopErr, ok := errors.AsType[*streamLoopAbortError](err); ok {
			if m.handleRepetitionLoopAbort(run, sess.ID, loopErr, loopRetries, step, maxSteps, budget, *lastUsage) {
				return assembledAssistant{}, stepActionRetry
			}
			return assembledAssistant{}, stepActionDone
		}
		m.handleStepStreamError(turnCtx, run, err, step, maxSteps, budget)
		return assembledAssistant{}, stepActionDone
	}
	*loopRetries = 0
	m.completeAssistantStepBookkeeping(run, sess.ID, assembled, lastUsage)
	if m.abortIfTokenBudgetExceeded(run, assembled, step, maxSteps, budget) {
		return assembledAssistant{}, stepActionDone
	}
	if retryEmptyAssistantStep(turnCtx, run, assembled, emptyRetries) {
		return assembledAssistant{}, stepActionRetry
	}
	return assembled, stepActionProceed
}

func (m *Manager) abortIfTokenBudgetExceeded(run *activeRun, assembled assembledAssistant, step, maxSteps, budget int) bool {
	if code, msg := tokenBudgetExceeded(run, assembled); code != "" {
		m.finishError(run, code, msg, false, step, maxSteps, budget)
		return true
	}
	return false
}

// tokenBudgetExceeded accumulates per-step usage deltas for an unattended
// turn (and any shared parallel DAG group budget) and reports a typed budget
// error once a cap is exceeded. Caps are judged on delta vs the turn-start
// session baseline, never on cumulative session counters.
func tokenBudgetExceeded(run *activeRun, assembled assembledAssistant) (string, string) {
	if assembled.usage == nil {
		return "", ""
	}
	inUsed := int(run.tokenUsedIn.Add(int64(assembled.usage.PromptTokens)))
	outUsed := int(run.tokenUsedOut.Add(int64(assembled.usage.CompletionTokens)))
	if run.groupBudget != nil {
		if code, msg := run.groupBudget.charge(int64(assembled.usage.PromptTokens), int64(assembled.usage.CompletionTokens)); code != "" {
			return code, msg
		}
	}
	if run.tokenCapIn > 0 && inUsed > run.tokenCapIn {
		return "TOKEN_BUDGET_EXCEEDED", fmt.Sprintf("automation turn used %d input tokens, exceeding cap %d", inUsed, run.tokenCapIn)
	}
	if run.tokenCapOut > 0 && outUsed > run.tokenCapOut {
		return "TOKEN_BUDGET_EXCEEDED", fmt.Sprintf("automation turn used %d output tokens, exceeding cap %d", outUsed, run.tokenCapOut)
	}
	return "", ""
}

func (m *Manager) advanceAfterAssistantMessage(
	turnCtx context.Context,
	run *activeRun,
	sess store.Session,
	assistantMsgID, userGoal string,
	step, maxSteps, budget, maxConsecErrors int,
	assembled assembledAssistant,
	consecToolErrors, lengthRetries *int,
	lastUsage *engine.ChatUsage,
) bool {
	if len(assembled.toolCalls) == 0 {
		return m.handleNoToolCallsStep(turnCtx, run, sess, assembled, step, maxSteps, budget, lengthRetries, lastUsage)
	}
	*lengthRetries = 0
	return m.handleToolCallsStep(turnCtx, run, sess, assistantMsgID, userGoal, step, maxSteps, budget, maxConsecErrors, assembled.toolCalls, consecToolErrors, lastUsage)
}

func (m *Manager) handleRepetitionLoopAbort(
	run *activeRun,
	sessionID string,
	loopErr *streamLoopAbortError,
	loopRetries *int,
	step, maxSteps, budget int,
	lastUsage *engine.ChatUsage,
) bool {
	*loopRetries++
	run.mu.Lock()
	run.reasoning.Reset()
	run.content.Reset()
	run.mu.Unlock()
	run.ap.recordAssistantAnomaly(m.nowFn().UTC(), "loop_aborted", fmt.Sprintf("%s %s (%dB)", loopErr.channel, loopErr.reason, loopErr.chars))
	m.emitWarning(sessionID, "STEP_REPETITION_LOOP_ABORTED",
		fmt.Sprintf("Aborted repetitive %s loop (%s) after %d bytes (attempt %d/%d).", loopErr.channel, loopErr.reason, loopErr.chars, *loopRetries, maxLoopAbortRetries),
		map[string]any{
			"channel": loopErr.channel,
			"reason":  loopErr.reason,
			"bytes":   loopErr.chars,
			"attempt": *loopRetries,
			"step":    step,
		})
	if *loopRetries <= maxLoopAbortRetries {
		run.setRetrySamplingBoost(true)
		run.pushStepNudge("[Loop guard] An unpersisted draft generation hit a repetition loop and was discarded. Keep internal reasoning brief, avoid cyclic re-evaluation, and immediately emit your next tool call or a concise final response.")
		return true
	}
	detail := fmt.Sprintf("Paused after %d consecutive repetitive %s loops (%s).", *loopRetries, loopErr.channel, loopErr.reason)
	m.finishPausedWithDetail(run, store.PauseReasonRepeatedToolErrors, "repetition_loop", detail, step, maxSteps, budget, lastUsage)
	return false
}

func (m *Manager) recordAssistantStepTelemetry(run *activeRun, assembled assembledAssistant) {
	if run == nil || run.ap == nil {
		return
	}
	now := m.nowFn().UTC()
	if isTruncatedFinish(assembled.finishReason) {
		detail := "finish_reason=" + assembled.finishReason
		if assembled.usage != nil {
			detail = fmt.Sprintf("finish_reason=%s reasoning=%d completion=%d", assembled.finishReason, assembled.usage.ReasoningTokens, assembled.usage.CompletionTokens)
		}
		run.ap.recordAssistantAnomaly(now, "truncated_length", detail)
		return
	}
	if assembled.usage != nil && assembled.usage.ReasoningTokens >= highReasoningAnomalyThreshold {
		run.ap.recordAssistantAnomaly(now, "high_reasoning", fmt.Sprintf("reasoning=%d completion=%d", assembled.usage.ReasoningTokens, assembled.usage.CompletionTokens))
		return
	}
	run.ap.clearAssistantAnomalyStreak()
}

func (m *Manager) completeAssistantStepBookkeeping(run *activeRun, sessionID string, assembled assembledAssistant, lastUsage **engine.ChatUsage) {
	run.setRetrySamplingBoost(false)
	run.ap.clearNudges()
	run.clearStepNudges()
	m.ackSkillNoticeDelivered(sessionID, run, assembled.skillNoticeSeq, assembled.skillNoticeSkills)
	run.consumeSteers(assembled.steerCount)
	if assembled.usage != nil {
		*lastUsage = assembled.usage
	}
	m.recordAssistantStepTelemetry(run, assembled)
}

func retryEmptyAssistantStep(ctx context.Context, run *activeRun, assembled assembledAssistant, emptyRetries *int) bool {
	if !shouldRetryEmptyAssistantStep(ctx, assembled, *emptyRetries) {
		*emptyRetries = 0
		return false
	}
	*emptyRetries++
	if isTruncatedFinish(assembled.finishReason) {
		run.setRetrySamplingBoost(true)
	}
	run.pushStepNudge("Your previous response contained no visible output or tool call. Please either invoke your next tool or provide a clear written response.")
	return true
}

func shouldRetryEmptyAssistantStep(ctx context.Context, assembled assembledAssistant, emptyRetries int) bool {
	return ctx.Err() == nil && emptyRetries < 2 && strings.TrimSpace(assembled.content) == "" && len(assembled.toolCalls) == 0
}

func (m *Manager) loadStepSession(turnCtx context.Context, run *activeRun, initSess store.Session, step, maxSteps, budget int) (store.Session, bool) {
	if step <= 1 {
		return initSess, true
	}
	sess, err := m.store.GetSession(turnCtx, run.sessionID)
	if err != nil {
		m.finishError(run, "STORE_ERROR", err.Error(), false, step, maxSteps, budget)
		return store.Session{}, false
	}
	return sess, true
}

func (m *Manager) handleNoToolCallsStep(
	turnCtx context.Context,
	run *activeRun,
	sess store.Session,
	assembled assembledAssistant,
	step, maxSteps, budget int,
	lengthRetries *int,
	lastUsage *engine.ChatUsage,
) bool {
	if len(run.peekSteers()) > 0 {
		return true
	}
	if run.subagentDepth == 0 && m.drainSteerMessages(turnCtx, sess.ID, run.turnID) {
		return true
	}
	if isTruncatedFinish(assembled.finishReason) && *lengthRetries < maxLengthContinuationRetries {
		*lengthRetries++
		details := map[string]any{
			"finish_reason": assembled.finishReason,
			"attempt":       *lengthRetries,
			"step":          step,
		}
		if assembled.usage != nil {
			details["reasoning_tokens"] = assembled.usage.ReasoningTokens
			details["completion_tokens"] = assembled.usage.CompletionTokens
		}
		m.emitWarning(sess.ID, "STEP_TRUNCATED_LENGTH",
			fmt.Sprintf("Step hit max_tokens ceiling before finishing (%d/%d); continuing concisely.", *lengthRetries, maxLengthContinuationRetries),
			details)
		run.setRetrySamplingBoost(true)
		run.pushStepNudge("[Output limit reached] Your previous step hit the max_tokens limit before emitting a tool call or completing your answer. Keep reasoning brief and immediately emit the next tool call or complete your response.")
		return true
	}
	*lengthRetries = 0
	if m.maybeContinueAutopilotVerification(turnCtx, run, sess, step, maxSteps) {
		return true
	}
	finishReason := assembled.finishReason
	if finishReason == "" {
		finishReason = "stop"
	}
	m.finishCompleted(run, store.SessionIdle, store.PauseReasonNone, finishReason, step, maxSteps, budget, lastUsage)
	if run.subagentDepth == 0 {
		m.maybeStartNextQueuedTurn(run.sessionID)
	}
	return false
}

func (m *Manager) handleToolCallsStep(
	turnCtx context.Context,
	run *activeRun,
	sess store.Session,
	assistantMsgID, userGoal string,
	step, maxSteps, budget, maxConsecErrors int,
	toolCalls []engine.ToolCall,
	consecToolErrors *int,
	lastUsage *engine.ChatUsage,
) bool {
	if paused, stopped := m.runStepTools(turnCtx, run, sess, assistantMsgID, userGoal, step, maxSteps, budget, maxConsecErrors, toolCalls, consecToolErrors); stopped {
		m.finishStopped(run, budget, step, maxSteps)
		return false
	} else if paused {
		if detail := run.ap.takeIdenticalFailDetail(); detail != "" {
			m.finishPausedWithDetail(run, store.PauseReasonRepeatedToolErrors, "repeated_tool_errors", detail, step, maxSteps, budget, lastUsage)
			return false
		}
		m.finishCompleted(run, store.SessionPaused, store.PauseReasonRepeatedToolErrors, "repeated_tool_errors", step, maxSteps, budget, lastUsage)
		return false
	}
	if run.subagentDepth == 0 {
		m.drainSteerMessages(turnCtx, sess.ID, run.turnID)
	}
	planUpdated := slices.ContainsFunc(toolCalls, func(tc engine.ToolCall) bool {
		return tc.Function.Name == "update_plan"
	})
	m.maybeNudgeStalePlan(turnCtx, run, sess, planUpdated)
	compacted := m.maybeAutoCompact(turnCtx, run.sessionID, budget)
	return !m.runAutopilotPostStepChecks(turnCtx, run, sess, step, maxSteps, budget, compacted, lastUsage)
}

func (m *Manager) cleanupActiveRun(run *activeRun) {
	run.cancel()
	m.releaseActiveRunMapping(run)
	close(run.done)
}

func (m *Manager) releaseActiveRunMapping(run *activeRun) {
	m.mu.Lock()
	if m.activeRuns[run.sessionID] == run {
		delete(m.activeRuns, run.sessionID)
		m.promoteUnconsumedSkillDeltaLocked(run.sessionID)
	}
	m.mu.Unlock()
}

func resetRunStep(run *activeRun, step int) {
	run.mu.Lock()
	run.step = step
	run.reasoning.Reset()
	run.content.Reset()
	run.mu.Unlock()
}

func (m *Manager) handleStepStreamError(ctx context.Context, run *activeRun, err error, step, maxSteps, budget int) {
	if ctx.Err() != nil {
		m.finishStopped(run, budget, step, maxSteps)
		return
	}
	code := "ENGINE_ERROR"
	if errors.Is(err, engine.ErrEngineUnavailable) {
		code = "ENGINE_UNAVAILABLE"
	}
	m.finishError(run, code, err.Error(), true, step, maxSteps, budget)
}

func (m *Manager) runStepTools(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	assistantMsgID, userGoal string,
	_, maxSteps, budget, maxConsecErrors int,
	toolCalls []engine.ToolCall,
	consecToolErrors *int,
) (paused, stopped bool) {
	if len(toolCalls) > 1 {
		return m.runStepToolsMulti(ctx, run, sess, assistantMsgID, userGoal, maxSteps, budget, maxConsecErrors, toolCalls, consecToolErrors)
	}
	for _, tc := range toolCalls {
		if ctx.Err() != nil {
			return false, true
		}
		// Reload session before each tool call so mid-step approval_mode downgrades apply immediately.
		currentSess := sess
		if fresh, err := m.store.GetSession(ctx, sess.ID); err == nil {
			currentSess = fresh
		}
		toolErrored := m.executeOneToolCall(ctx, run, currentSess, assistantMsgID, userGoal, maxSteps, budget, tc)
		if ctx.Err() != nil {
			return false, true
		}
		if run.ap.takeIdenticalFailDetail() != "" {
			return true, false
		}
		if toolErrored {
			*consecToolErrors++
			if *consecToolErrors >= maxConsecErrors {
				return true, false
			}
		} else {
			*consecToolErrors = 0
		}
	}
	return false, false
}

func (m *Manager) maybeAutoCompact(ctx context.Context, sessionID string, budget int) bool {
	refreshed, err := m.store.GetSession(ctx, sessionID)
	if err != nil {
		return false
	}
	ratio := m.settings.Get().Ergonomic.CompactionThresholdRatio
	if ratio <= 0 {
		ratio = config.DefaultCompactionThresholdRatio
	}
	threshold := int(float64(budget) * ratio)
	if refreshed.LastPromptTokens >= threshold && threshold > 0 {
		if _, _, cErr := m.compactSession(ctx, refreshed, defaultKeepTailCount, "auto_75pct", budget); cErr != nil {
			m.logger.Warn("auto-compaction failed", "session_id", refreshed.ID, "error", cErr)
			return false
		}
		return true
	}
	return false
}

func (m *Manager) runLLMStepWithOverflowRetry(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	settings config.Settings,
	budget int,
) (assembledAssistant, error) {
	assembled, err := m.streamOneAssistantStep(ctx, run, sess, settings, budget)
	if err != nil && errors.Is(err, engine.ErrContextLengthExceeded) {
		if _, _, cErr := m.compactSession(ctx, sess, defaultKeepTailCount, "context_overflow", budget); cErr == nil {
			run.mu.Lock()
			run.reasoning.Reset()
			run.content.Reset()
			run.mu.Unlock()
			return m.streamOneAssistantStep(ctx, run, sess, settings, budget)
		}
	}
	return assembled, err
}

// ResolveSessionWebEnabled returns whether web tools are active for a session,
// enforcing disk-locked AllowWebTools over session params and ergonomic defaults.
func ResolveSessionWebEnabled(paramsJSON string, settings config.Settings) bool {
	if !settings.Locked.AllowWebTools {
		return false
	}
	if strings.TrimSpace(paramsJSON) != "" {
		var parsed struct {
			WebEnabled *bool `json:"web_enabled"`
		}
		if err := json.Unmarshal([]byte(paramsJSON), &parsed); err == nil && parsed.WebEnabled != nil {
			return *parsed.WebEnabled
		}
	}
	return settings.Ergonomic.DefaultWebTools
}

func resolveStepMaxTokens(paramsJSON string, budget int) int {
	val := defaultAgentMaxTokens
	if paramsJSON != "" {
		var parsed struct {
			MaxTokens *int `json:"max_tokens"`
		}
		if err := json.Unmarshal([]byte(paramsJSON), &parsed); err == nil && parsed.MaxTokens != nil && *parsed.MaxTokens > 0 {
			val = *parsed.MaxTokens
		}
	}
	if budget > 0 && val > budget/2 {
		half := max(minAgentMaxTokens, budget/2)
		val = min(val, half)
	}
	return val
}

type stepStreamState struct {
	run              *activeRun
	sessionID        string
	modelID          string
	compactionID     string
	configuredEffort string
	out              assembledAssistant
	tcByIdx          map[int]*engine.ToolCall
	textBuf          strings.Builder
	reasBuf          strings.Builder
	reasDetector     *streamLoopDetector
	textDetector     *streamLoopDetector
	loopAbort        *streamLoopAbortError
	cancelStep       context.CancelFunc
}

func (m *Manager) buildStepChatRequest(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	settings config.Settings,
	budget int,
) (req engine.ChatRequest, promptFlags turnPromptFlags, configuredEffort string, steerCount int, skillNoticeSeq uint64, skillNoticeSkills []config.SkillEntry, err error) {
	chatMsgs, promptFlags, err := m.buildChatMessages(ctx, sess, settings)
	if err != nil {
		return engine.ChatRequest{}, turnPromptFlags{}, "", 0, 0, nil, err
	}
	for _, nudge := range run.ap.peekNudges() {
		chatMsgs = append(chatMsgs, engine.ChatMessage{Role: "user", Content: nudge})
	}
	for _, nudge := range run.peekStepNudges() {
		chatMsgs = append(chatMsgs, engine.ChatMessage{Role: "user", Content: nudge})
	}
	skillNoticeSeq, skillNoticeSkills = appendRunSkillNotice(&chatMsgs, run)
	steers := run.peekSteers()
	for _, steer := range steers {
		chatMsgs = append(chatMsgs, engine.ChatMessage{Role: "user", Content: steer})
	}

	sampling, effort, configuredEffort := m.resolveEffectiveStepSampling(run, sess, settings, promptFlags.compactionID)
	if run.hasRetrySamplingBoost() {
		applyLoopRetrySamplingBoost(&sampling)
	}
	maxTok := resolveStepMaxTokens(sess.ParamsJSON, budget)
	req = engine.ChatRequest{
		Model:             stringValue(sess.ModelID),
		Messages:          chatMsgs,
		Tools:             m.resolveTurnTools(run, sess, settings, promptFlags),
		Stream:            true,
		Temperature:       sampling.Temperature,
		TopP:              sampling.TopP,
		TopK:              sampling.TopK,
		RepetitionPenalty: sampling.RepetitionPenalty,
		MaxTokens:         &maxTok,
		ReasoningEffort:   effort,
		CachePrompt:       true,
		CacheSalt:         sess.CacheSalt,
		SessionID:         sess.QwgSessionID,
		ParallelToolCalls: true,
		RequestID:         "req_" + store.NewID(),
	}
	return req, promptFlags, configuredEffort, len(steers), skillNoticeSeq, skillNoticeSkills, nil
}

func (m *Manager) handleStepStreamChunk(st *stepStreamState, ch engine.ChatChunk) error {
	if ch.RequestID != "" {
		st.out.requestID = ch.RequestID
	}
	if ch.DecisionRoute != "" && st.configuredEffort == "auto" {
		m.latchDecisionRouteEffort(st.sessionID, st.modelID, st.compactionID, st.configuredEffort, ch.DecisionRoute)
	}
	if err := m.consumeStreamDelta(st, "reasoning", ch.ReasoningDelta, &st.reasBuf, st.reasDetector); err != nil {
		return err
	}
	if err := m.consumeStreamDelta(st, "content", ch.TextDelta, &st.textBuf, st.textDetector); err != nil {
		return err
	}
	mergeToolCallDeltas(st.tcByIdx, ch.ToolCallDeltas)
	if ch.FinishReason != "" {
		st.out.finishReason = ch.FinishReason
	}
	if ch.Usage != nil {
		u := *ch.Usage
		st.out.usage = &u
	}
	return nil
}

func (m *Manager) consumeStreamDelta(st *stepStreamState, channel, delta string, buf *strings.Builder, det *streamLoopDetector) error {
	if delta == "" {
		return nil
	}
	recordStreamDelta(st.run, channel, delta, buf)
	m.emitAssistantDelta(st.run, channel, delta)
	if tripped, reason := det.Write(delta); tripped {
		st.loopAbort = &streamLoopAbortError{channel: channel, reason: reason, chars: buf.Len()}
		st.cancelStep()
		return st.loopAbort
	}
	return nil
}

func (m *Manager) streamOneAssistantStep(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	settings config.Settings,
	budget int,
) (assembledAssistant, error) {
	req, promptFlags, configuredEffort, steerCount, skillNoticeSeq, skillNoticeSkills, err := m.buildStepChatRequest(ctx, run, sess, settings, budget)
	if err != nil {
		return assembledAssistant{}, err
	}

	stepCtx, cancelStep := context.WithCancel(ctx)
	defer cancelStep()

	st := &stepStreamState{
		run:              run,
		sessionID:        sess.ID,
		modelID:          req.Model,
		compactionID:     promptFlags.compactionID,
		configuredEffort: configuredEffort,
		tcByIdx:          make(map[int]*engine.ToolCall),
		reasDetector:     newStreamLoopDetector(true),
		textDetector:     newStreamLoopDetector(false),
		cancelStep:       cancelStep,
	}

	err = m.engine.StreamChat(stepCtx, req, func(ch engine.ChatChunk) error {
		return m.handleStepStreamChunk(st, ch)
	})
	if st.loopAbort != nil {
		return assembledAssistant{}, st.loopAbort
	}
	if err != nil {
		return assembledAssistant{}, err
	}

	st.out.reasoning = st.reasBuf.String()
	st.out.content = st.textBuf.String()
	st.out.toolCalls = finalizeToolCalls(st.tcByIdx)
	st.out.steerCount = steerCount
	st.out.skillNoticeSeq = skillNoticeSeq
	st.out.skillNoticeSkills = skillNoticeSkills
	return st.out, nil
}

func appendRunSkillNotice(chatMsgs *[]engine.ChatMessage, run *activeRun) (uint64, []config.SkillEntry) {
	notice, seq, skills := run.peekSkillNotice()
	if notice == "" {
		return 0, nil
	}
	*chatMsgs = append(*chatMsgs, engine.ChatMessage{Role: "user", Content: notice})
	return seq, skills
}

func (m *Manager) resolveTurnTools(
	run *activeRun,
	sess store.Session,
	settings config.Settings,
	promptFlags turnPromptFlags,
) []engine.ToolDef {
	defs := m.tools.FrozenDefinitions()
	if run != nil && run.allowedTools != nil && !run.forkedPrefix {
		if ResolveSessionWebEnabled(sess.ParamsJSON, settings) {
			defs = append(defs, tools.WebToolDefs()...)
		}
		return filterToolDefs(defs, run.allowedTools)
	}

	turnTools := make([]engine.ToolDef, 0, len(defs)+9)
	turnTools = append(turnTools, defs...)
	unattended := run != nil && run.unattended
	turnTools = appendPlanningAndProcessTools(turnTools, run, unattended)
	return m.appendOptionalTurnTools(turnTools, run, sess, settings, promptFlags, unattended)
}

func appendPlanningAndProcessTools(turnTools []engine.ToolDef, run *activeRun, unattended bool) []engine.ToolDef {
	if unattended {
		turnTools = append(turnTools, tools.UpdatePlanToolDef())
	} else {
		turnTools = append(turnTools, tools.PlanningToolDefs()...)
	}
	turnTools = append(turnTools, tools.ManageProcessToolDef())
	if run == nil || run.forkedPrefix || run.subagentDepth < defaultSubagentMaxDepth {
		turnTools = append(turnTools, tools.DelegateTaskToolDef())
	}
	return turnTools
}

func (m *Manager) appendOptionalTurnTools(
	turnTools []engine.ToolDef,
	run *activeRun,
	sess store.Session,
	settings config.Settings,
	promptFlags turnPromptFlags,
	unattended bool,
) []engine.ToolDef {
	needMCPBridge := promptFlags.appendMCPBridge
	if sc, ok := m.tools.(interface{ HasMCPSearch() bool }); ok && sc.HasMCPSearch() {
		turnTools = append(turnTools, tools.SearchMCPToolsDef())
		needMCPBridge = true
	}
	if ResolveSessionWebEnabled(sess.ParamsJSON, settings) {
		turnTools = append(turnTools, tools.WebToolDefs()...)
	}
	if needMCPBridge {
		turnTools = append(turnTools, tools.CallMCPToolDef())
	}
	if promptFlags.appendLoadSkill {
		turnTools = append(turnTools, tools.LoadSkillToolDef())
	}
	if m.shouldExposeManageAutomation(run, unattended) {
		turnTools = append(turnTools, tools.ManageAutomationToolDef())
	}
	if m.shouldExposeManageMCPServers(run, unattended) {
		turnTools = append(turnTools, tools.ManageMCPServersToolDef())
	}
	if m.shouldExposeManageSkills(run, unattended) {
		turnTools = append(turnTools, tools.ManageSkillsToolDef())
	}
	if m.vault != nil {
		includeReq := !unattended && (run == nil || run.subagentDepth == 0)
		turnTools = append(turnTools, tools.VaultToolDefs(includeReq)...)
	}
	return turnTools
}

func (m *Manager) shouldExposeManageAutomation(run *activeRun, unattended bool) bool {
	if unattended || m.automationHandler.Load() == nil {
		return false
	}
	return run == nil || run.subagentDepth == 0 || run.forkedPrefix
}

func (m *Manager) shouldExposeManageMCPServers(run *activeRun, unattended bool) bool {
	if unattended || m.mcpServersHandler.Load() == nil {
		return false
	}
	return run == nil || run.subagentDepth == 0 || run.forkedPrefix
}

func (m *Manager) shouldExposeManageSkills(run *activeRun, unattended bool) bool {
	if unattended {
		return false
	}
	return run == nil || run.subagentDepth == 0 || run.forkedPrefix
}

func recordStreamDelta(run *activeRun, kind, delta string, buf *strings.Builder) {
	if run.onActivity != nil {
		run.onActivity()
	}
	buf.WriteString(delta)
	run.mu.Lock()
	if kind == "reasoning" {
		run.reasoning.WriteString(delta)
	} else {
		run.content.WriteString(delta)
	}
	run.mu.Unlock()
}

func filterToolDefs(defs []engine.ToolDef, allowed []string) []engine.ToolDef {
	out := make([]engine.ToolDef, 0, len(allowed))
	for _, d := range defs {
		if slices.Contains(allowed, d.Function.Name) {
			out = append(out, d)
		}
	}
	return out
}

func (m *Manager) emitSubagentStepProgress(run *activeRun, step, maxSteps int) {
	if run != nil && run.parentSessionID != "" && run.subagentRunID != "" {
		m.emitSubagentProgress(run.parentSessionID, run.subagentRunID, step, maxSteps)
	}
}

func mergeToolCallDeltas(tcByIdx map[int]*engine.ToolCall, deltas []engine.ToolCallDelta) {
	for _, d := range deltas {
		tc, exists := tcByIdx[d.Index]
		if !exists {
			tc = &engine.ToolCall{Type: "function"}
			tcByIdx[d.Index] = tc
		}
		if d.ID != "" {
			tc.ID = d.ID
		}
		if d.Type != "" {
			tc.Type = d.Type
		}
		if d.Function.Name != "" {
			tc.Function.Name += d.Function.Name
		}
		if d.Function.Arguments != "" {
			tc.Function.Arguments += d.Function.Arguments
		}
	}
}

func finalizeToolCalls(tcByIdx map[int]*engine.ToolCall) []engine.ToolCall {
	if len(tcByIdx) == 0 {
		return nil
	}
	indices := make([]int, 0, len(tcByIdx))
	for idx := range tcByIdx {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	out := make([]engine.ToolCall, 0, len(indices))
	for i, idx := range indices {
		tc := *tcByIdx[idx]
		if tc.ID == "" {
			tc.ID = fmt.Sprintf("call_%d_%s", i, store.NewID()[:8])
		}
		if tc.Type == "" {
			tc.Type = "function"
		}
		if strings.TrimSpace(tc.Function.Arguments) == "" {
			tc.Function.Arguments = "{}"
		}
		out = append(out, tc)
	}
	return out
}

func (m *Manager) persistAssistantMessage(
	ctx context.Context,
	run *activeRun,
	sessionID string,
	assembled assembledAssistant,
) (store.Message, error) {
	parts := make([]store.MessagePart, 0, 2+len(assembled.toolCalls))
	if assembled.reasoning != "" {
		r := assembled.reasoning
		parts = append(parts, store.MessagePart{Kind: store.PartReasoning, TextBody: &r})
	}
	if assembled.content != "" {
		c := assembled.content
		parts = append(parts, store.MessagePart{Kind: store.PartText, TextBody: &c})
	}
	for _, tc := range assembled.toolCalls {
		raw, _ := json.Marshal(tc)
		s := string(raw)
		parts = append(parts, store.MessagePart{Kind: store.PartToolCall, PayloadJSON: &s})
	}
	for i := range parts {
		parts[i].ID = store.NewID()
		parts[i].Seq = i + 1
	}

	var usageJSON *string
	if assembled.usage != nil {
		if raw, err := json.Marshal(assembled.usage); err == nil {
			s := string(raw)
			usageJSON = &s
		}
	}
	var respID *string
	if assembled.requestID != "" {
		s := assembled.requestID
		respID = &s
	}

	msg, err := m.store.AppendMessage(ctx, store.Message{
		SessionID:     sessionID,
		Role:          store.RoleAssistant,
		QwgResponseID: respID,
		UsageJSON:     usageJSON,
	}, parts)
	if err != nil {
		return store.Message{}, err
	}
	for i := range parts {
		parts[i].MessageID = msg.ID
	}

	if assembled.usage != nil {
		_ = m.store.UpdateSessionTokens(
			ctx,
			sessionID,
			assembled.usage.PromptTokens,
			assembled.usage.CompletionTokens,
			assembled.usage.CachedTokens,
			assembled.usage.PromptTokens,
		)
	}

	payload, _ := json.Marshal(map[string]any{
		"turn_id": run.turnID,
		"message": ToMessageDTO(msg, parts),
	})
	m.hub.Publish(sessionID, Event{
		TurnID:    run.turnID,
		Type:      "assistant.message",
		Payload:   payload,
		Timestamp: m.nowFn().UTC(),
	})
	return msg, nil
}

type turnPromptFlags struct {
	appendMCPBridge bool
	appendLoadSkill bool
	compactionID    string
}

func pickFirstFloat(vals ...*float64) *float64 {
	for _, v := range vals {
		if v != nil {
			return v
		}
	}
	return nil
}

func pickFirstInt(vals ...*int) *int {
	for _, v := range vals {
		if v != nil {
			return v
		}
	}
	return nil
}

func resolveSamplingCascade(turnP *SamplingParams, sessP SamplingParams, globalTemp *float64, presetP *config.PresetSampling) (out SamplingParams, turnEffort, presetEffort string) {
	var tTemp, tTopP, tRep, pTemp, pTopP, pRep *float64
	var tTopK, pTopK *int
	if turnP != nil {
		tTemp, tTopP, tTopK, tRep, turnEffort = turnP.Temperature, turnP.TopP, turnP.TopK, turnP.RepetitionPenalty, turnP.ReasoningEffort
	}
	if presetP != nil {
		pTemp, pTopP, pTopK, pRep, presetEffort = presetP.Temperature, presetP.TopP, presetP.TopK, presetP.RepetitionPenalty, presetP.ReasoningEffort
	}
	out = SamplingParams{
		Temperature:       pickFirstFloat(tTemp, sessP.Temperature, globalTemp, pTemp),
		TopP:              pickFirstFloat(tTopP, sessP.TopP, pTopP),
		TopK:              pickFirstInt(tTopK, sessP.TopK, pTopK),
		RepetitionPenalty: pickFirstFloat(tRep, sessP.RepetitionPenalty, pRep),
	}
	return out, turnEffort, presetEffort
}

func resolveEffortCascade(candidates ...string) string {
	for _, c := range candidates {
		if c != "" && c != "inherit" {
			return c
		}
	}
	return ""
}

func (m *Manager) resolveEffectiveStepSampling(run *activeRun, sess store.Session, settings config.Settings, compID string) (out SamplingParams, effort, configuredEffort string) {
	sessP := ParseSessionSamplingParams(sess.ParamsJSON)
	var presetP *config.PresetSampling
	if preset, ok := config.FindPreset(sess.PresetID); ok {
		presetP = preset.Sampling
	}
	var turnP *SamplingParams
	if run != nil {
		turnP = run.turnSampling
	}
	out, turnEffort, presetEffort := resolveSamplingCascade(turnP, sessP, settings.Ergonomic.DefaultTemperature, presetP)
	effort = resolveEffortCascade(turnEffort, sessP.ReasoningEffort, settings.Ergonomic.DefaultReasoningEffort, presetEffort)
	out.ReasoningEffort = effort
	configuredEffort = strings.ToLower(strings.TrimSpace(effort))
	modelID := stringValue(sess.ModelID)
	if configuredEffort == "auto" {
		if latched := m.getLatchedEffort(sess.ID, modelID, compID, configuredEffort); latched != "" {
			effort = latched
		}
	} else {
		m.clearLatchedEffort(sess.ID)
	}
	return out, effort, configuredEffort
}

func (m *Manager) latchDecisionRouteEffort(sessionID, modelID, compID, configuredEffort, route string) {
	if resolved := parseDecisionRouteEffort(route); resolved != "" {
		m.setLatchedEffort(sessionID, modelID, compID, configuredEffort, resolved)
	}
}

func (m *Manager) buildChatMessages(
	ctx context.Context,
	sess store.Session,
	settings config.Settings,
) ([]engine.ChatMessage, turnPromptFlags, error) {
	msgs, partsByMsg, err := m.store.ListMessages(ctx, sess.ID)
	if err != nil {
		return nil, turnPromptFlags{}, err
	}
	comp, hasComp, err := m.store.LatestCompaction(ctx, sess.ID)
	if err != nil {
		return nil, turnPromptFlags{}, err
	}

	compID := ""
	if hasComp {
		compID = comp.ID
	}
	instructionsSection := m.resolveSessionInstructionsBaseline(sess, compID)
	isIsolatedChild := sess.ParentSessionID != nil && (sess.ForkFromSeq == nil || *sess.ForkFromSeq == 0)
	var (
		skillsSection string
		hasSkills     bool
		sysPrompt     string
	)
	compSummary := comp.SummaryText
	if hasComp {
		if artPaths := m.listArtifactRelPathsForCompaction(ctx, sess.ID); len(artPaths) > 0 {
			compSummary = strings.TrimSpace(compSummary) + "\n\nExisting conversation artifacts:\n- " + strings.Join(artPaths, "\n- ")
		}
	}
	if isIsolatedChild {
		sysPrompt = resolveSystemPrompt("custom", sess.SystemPrompt, settings.Ergonomic.DefaultSystemPrompt, instructionsSection, "", false, false, false, compSummary, hasComp)
		if slices.Contains(m.activeRunAllowedTools(sess.ID), "edit_file") || slices.Contains(m.activeRunAllowedTools(sess.ID), "run_shell") {
			sysPrompt += "\n\n" + artifactsAndScratchPromptSection()
		} else {
			sysPrompt += "\n\n" + artifactsAndScratchReadOnlyPromptSection()
		}
	} else {
		skillsSection, hasSkills = m.resolveSessionSkillsBaseline(sess, compID)
		apEnabled := ResolveSessionAutopilot(sess.ParamsJSON).Enabled
		planMode := ResolveSessionPlanMode(sess.ParamsJSON)
		goalMode := ResolveSessionGoalMode(sess.ParamsJSON)
		sysPrompt = resolveSystemPrompt(sess.PresetID, sess.SystemPrompt, settings.Ergonomic.DefaultSystemPrompt, instructionsSection, skillsSection, apEnabled || goalMode, planMode, goalMode, compSummary, hasComp)
	}
	flags := turnPromptFlags{appendLoadSkill: hasSkills, compactionID: compID}
	out := m.appendActiveChatHistory(ctx, []engine.ChatMessage{{Role: "system", Content: sysPrompt}}, msgs, partsByMsg, &flags)
	return out, flags, nil
}

func (m *Manager) appendActiveChatHistory(
	ctx context.Context,
	out []engine.ChatMessage,
	msgs []store.Message,
	partsByMsg map[string][]store.MessagePart,
	flags *turnPromptFlags,
) []engine.ChatMessage {
	var pendingCalls []engine.ToolCall
	answeredIDs := make(map[string]struct{})
	for _, msg := range msgs {
		if msg.CompactionState != store.CompactionActive {
			continue
		}
		if msg.Role != store.RoleTool {
			out = flushOrphanedToolCalls(out, pendingCalls, answeredIDs)
			pendingCalls = nil
			clear(answeredIDs)
		}
		if msg.Role == store.RoleUser {
			if _, usesMCP := extractInjectedContext(partsByMsg[msg.ID]); usesMCP {
				flags.appendMCPBridge = true
			}
		}
		cm, ok := m.buildOneChatMessage(ctx, msg, partsByMsg[msg.ID])
		if !ok {
			continue
		}
		out = append(out, cm)
		if msg.Role == store.RoleAssistant && len(cm.ToolCalls) > 0 {
			pendingCalls = append(pendingCalls, cm.ToolCalls...)
		} else if msg.Role == store.RoleTool && cm.ToolCallID != "" {
			answeredIDs[cm.ToolCallID] = struct{}{}
		}
	}
	return flushOrphanedToolCalls(out, pendingCalls, answeredIDs)
}

func flushOrphanedToolCalls(out []engine.ChatMessage, pendingCalls []engine.ToolCall, answeredIDs map[string]struct{}) []engine.ChatMessage {
	for _, tc := range pendingCalls {
		if _, ok := answeredIDs[tc.ID]; ok {
			continue
		}
		out = append(out, engine.ChatMessage{
			Role:       "tool",
			ToolCallID: tc.ID,
			Name:       tc.Function.Name,
			Content:    "[Tool execution was interrupted when the daemon restarted]",
		})
	}
	return out
}

func (m *Manager) activeRunAllowedTools(sessionID string) []string {
	m.mu.Lock()
	run := m.activeRuns[sessionID]
	m.mu.Unlock()
	if run == nil {
		return nil
	}
	return run.allowedTools
}

func artifactsAndScratchPromptSection() string {
	return "<artifacts_and_scratch>\n" +
		"- Keep the project workspace clean: create or modify repository files only when the user explicitly asks to change the project itself.\n" +
		"- Do NOT create git worktrees, `docs/plans/` files, or repo folders for draft plans, design docs, reviews, reports, or helper scripts unless the user explicitly asks to commit them into the repository.\n" +
		"- Write user-facing conversation deliverables (implementation plans, design docs, reports, reviews, SVG diagrams, charts, diffs, JSON/XML exports) to `@artifacts/<filename>` (shell: `$QWG_ARTIFACTS/<filename>`).\n" +
		"- Write one-off helper scripts, temporary data, and intermediate logs to `@scratch/<filename>` (shell: `$QWG_SCRATCH/<filename>`).\n" +
		"- `@artifacts/` and `@scratch/` work directly with `edit_file`, `read_file`, `search_files` (including subagents), and `$QWG_ARTIFACTS` / `$QWG_SCRATCH` in `run_shell`.\n" +
		"- Link created artifacts in replies as `[filename](@artifacts/filename)` or `[script](@scratch/script)` so the user can open them in the preview panel.\n" +
		"</artifacts_and_scratch>"
}

func artifactsAndScratchReadOnlyPromptSection() string {
	return "<artifacts_and_scratch>\n" +
		"- Conversation deliverables live at `@artifacts/<filename>` and temporary helper scripts/notes live at `@scratch/<filename>`.\n" +
		"- Both directories are readable directly via `read_file` and `search_files` (including bare `@artifacts` / `@scratch` to list contents).\n" +
		"</artifacts_and_scratch>"
}

func resolveSystemPrompt(presetID, sessPrompt, defaultPrompt, instructionsSection, skillsSection string, autopilot, planMode, goalMode bool, compSummary string, hasComp bool) string {
	var sysPrompt string
	effectivePreset := strings.TrimSpace(presetID)
	if planMode {
		effectivePreset = "architect-planner"
	}
	if effectivePreset != "" {
		sysPrompt = config.ResolveSystemPrompt(effectivePreset, sessPrompt)
	} else {
		sysPrompt = strings.TrimSpace(sessPrompt)
		if sysPrompt == "" {
			sysPrompt = strings.TrimSpace(defaultPrompt)
		}
		if sysPrompt == "" {
			sysPrompt = defaultAgentSystemPrompt
		}
	}
	if strings.TrimSpace(instructionsSection) != "" {
		sysPrompt += "\n\n" + strings.TrimSpace(instructionsSection)
	}
	if strings.TrimSpace(skillsSection) != "" {
		sysPrompt += "\n\n" + strings.TrimSpace(skillsSection)
	}
	if effectivePreset != "custom" {
		sysPrompt += "\n\n" + artifactsAndScratchPromptSection()
	}
	if planMode {
		sysPrompt += "\n\n" + planModeSystemPromptSection()
	} else {
		if autopilot {
			sysPrompt += "\n\n" + autopilotSystemPromptSection()
		}
		if goalMode {
			sysPrompt += "\n\n" + goalModeSystemPromptSection()
		}
	}
	if hasComp && strings.TrimSpace(compSummary) != "" {
		sysPrompt += "\n\n[Compacted session context]\n" + strings.TrimSpace(compSummary)
	}
	return sysPrompt
}

func (m *Manager) buildOneChatMessage(ctx context.Context, msg store.Message, parts []store.MessagePart) (engine.ChatMessage, bool) {
	switch msg.Role {
	case store.RoleSystem:
		txt := joinTextParts(parts)
		return engine.ChatMessage{Role: "system", Content: txt}, txt != ""
	case store.RoleUser:
		return m.buildUserChatMessage(ctx, parts), true
	case store.RoleAssistant:
		return buildAssistantChatMessage(parts), true
	case store.RoleTool:
		return buildToolChatMessage(parts), true
	default:
		return engine.ChatMessage{}, false
	}
}

func (m *Manager) buildUserChatMessage(ctx context.Context, parts []store.MessagePart) engine.ChatMessage {
	injected, _ := extractInjectedContext(parts)
	if !partsContainBlob(parts) {
		body := joinTextParts(parts)
		if injected != "" {
			if body != "" {
				body = injected + "\n\n" + body
			} else {
				body = injected
			}
		}
		return engine.ChatMessage{Role: "user", Content: body}
	}
	content := make([]map[string]any, 0, len(parts)+1)
	if injected != "" {
		content = append(content, map[string]any{"type": "text", "text": injected})
	}
	for _, p := range parts {
		if p.Kind == store.PartText && p.TextBody != nil && *p.TextBody != "" {
			content = append(content, map[string]any{"type": "text", "text": *p.TextBody})
			continue
		}
		if item, ok := m.buildBlobContentItem(ctx, p); ok {
			content = append(content, item)
		}
	}
	return engine.ChatMessage{Role: "user", Content: content}
}

func partsContainBlob(parts []store.MessagePart) bool {
	for _, p := range parts {
		if p.Kind == store.PartBlob && p.BlobID != nil {
			return true
		}
	}
	return false
}

func (m *Manager) buildBlobContentItem(ctx context.Context, p store.MessagePart) (map[string]any, bool) {
	if p.Kind != store.PartBlob || p.BlobID == nil {
		return nil, false
	}
	blob, raw, err := m.store.GetBlob(ctx, *p.BlobID)
	if err != nil {
		return nil, false
	}
	dataURL := fmt.Sprintf("data:%s;base64,%s", blob.MIME, base64.StdEncoding.EncodeToString(raw))
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(blob.MIME)), "video/") {
		return map[string]any{"type": "video_url", "video_url": map[string]string{"url": dataURL}}, true
	}
	return map[string]any{"type": "image_url", "image_url": map[string]string{"url": dataURL}}, true
}

func parseDecisionRouteEffort(route string) string {
	_, after, ok := strings.Cut(route, "->")
	if !ok {
		return ""
	}
	tail := strings.TrimSpace(after)
	end := strings.IndexAny(tail, " \t(,;:")
	if end >= 0 {
		tail = tail[:end]
	}
	switch strings.ToLower(strings.TrimSpace(tail)) {
	case "low", "medium", "high", "xhigh":
		return strings.ToLower(strings.TrimSpace(tail))
	default:
		return ""
	}
}

func applyLoopRetrySamplingBoost(sampling *SamplingParams) {
	if sampling == nil {
		return
	}
	if sampling.RepetitionPenalty == nil || *sampling.RepetitionPenalty < loopRetryMinRepetitionPenalty {
		v := loopRetryMinRepetitionPenalty
		sampling.RepetitionPenalty = &v
	}
	if sampling.Temperature != nil && *sampling.Temperature < loopRetryMinTemperature {
		v := loopRetryMinTemperature
		sampling.Temperature = &v
	}
}

func buildAssistantChatMessage(parts []store.MessagePart) engine.ChatMessage {
	var reasoning strings.Builder
	var text strings.Builder
	var toolCalls []engine.ToolCall
	for _, p := range parts {
		if p.Kind == store.PartReasoning && p.TextBody != nil {
			reasoning.WriteString(*p.TextBody)
		}
		if p.Kind == store.PartText && p.TextBody != nil {
			text.WriteString(*p.TextBody)
		}
		if p.Kind == store.PartToolCall && p.PayloadJSON != nil {
			var tc engine.ToolCall
			if err := json.Unmarshal([]byte(*p.PayloadJSON), &tc); err == nil && tc.Function.Name != "" {
				toolCalls = append(toolCalls, tc)
			}
		}
	}
	msg := engine.ChatMessage{Role: "assistant", Content: text.String(), ToolCalls: toolCalls}
	if r := reasoning.String(); strings.TrimSpace(r) != "" {
		if isDegenerateReasoning(r) {
			msg.ReasoningContent = sanitizeLoopingReasoning(r)
		} else {
			msg.ReasoningContent = r
		}
	}
	return msg
}

func buildToolChatMessage(parts []store.MessagePart) engine.ChatMessage {
	var callID, toolName, body string
	for _, p := range parts {
		if p.TextBody != nil {
			body += *p.TextBody
		}
		if p.PayloadJSON != nil {
			var meta struct {
				ToolCallID string `json:"tool_call_id"`
				ToolName   string `json:"tool_name"`
			}
			if err := json.Unmarshal([]byte(*p.PayloadJSON), &meta); err == nil {
				if meta.ToolCallID != "" {
					callID = meta.ToolCallID
				}
				if meta.ToolName != "" {
					toolName = meta.ToolName
				}
			}
		}
	}
	return engine.ChatMessage{Role: "tool", ToolCallID: callID, Name: toolName, Content: body}
}

func joinTextParts(parts []store.MessagePart) string {
	var sb strings.Builder
	for _, p := range parts {
		if p.Kind == store.PartText && p.TextBody != nil {
			sb.WriteString(*p.TextBody)
		}
	}
	return sb.String()
}

func (m *Manager) emitAssistantDelta(run *activeRun, channel, delta string) {
	payload, _ := json.Marshal(map[string]any{
		"turn_id": run.turnID,
		"channel": channel,
		"delta":   delta,
	})
	m.hub.Publish(run.sessionID, Event{
		TurnID:    run.turnID,
		Type:      "assistant.delta",
		Payload:   payload,
		Timestamp: m.nowFn().UTC(),
	})
}

func (m *Manager) emitToolEvent(sessionID, turnID, eventType string, run store.ToolRun) {
	payload, _ := json.Marshal(map[string]any{
		"turn_id":  turnID,
		"tool_run": ToToolRunDTO(run),
	})
	m.hub.Publish(sessionID, Event{
		TurnID:    turnID,
		Type:      eventType,
		Payload:   payload,
		Timestamp: m.nowFn().UTC(),
	})
}

func (m *Manager) emitSessionStatus(
	sessionID string,
	status store.SessionStatus,
	pauseReason store.PauseReason,
	stepCount, maxSteps, lastPromptTokens, contextBudget int,
) {
	var pausePtr *string
	if pauseReason != store.PauseReasonNone {
		s := string(pauseReason)
		pausePtr = &s
	}
	payload, _ := json.Marshal(map[string]any{
		"status":             string(status),
		"pause_reason":       pausePtr,
		"step_count":         stepCount,
		"max_steps":          maxSteps,
		"last_prompt_tokens": lastPromptTokens,
		"context_budget":     contextBudget,
	})
	m.hub.Publish(sessionID, Event{
		Type:      "session.status",
		Payload:   payload,
		Timestamp: m.nowFn().UTC(),
	})
}

func (m *Manager) finishCompleted(
	run *activeRun,
	status store.SessionStatus,
	pauseReason store.PauseReason,
	finishReason string,
	stepCount, maxSteps, budget int,
	usage *engine.ChatUsage,
) {
	bgCtx := context.Background()
	_ = m.store.UpdateSessionStatus(bgCtx, run.sessionID, status, pauseReason, nil)
	m.releaseActiveRunMapping(run)
	lastPrompt := 0
	if sess, err := m.store.GetSession(bgCtx, run.sessionID); err == nil {
		lastPrompt = sess.LastPromptTokens
	}
	m.emitSessionStatus(run.sessionID, status, pauseReason, stepCount, maxSteps, lastPrompt, budget)

	payload, _ := json.Marshal(map[string]any{
		"turn_id":       run.turnID,
		"finish_reason": finishReason,
		"step_count":    stepCount,
		"usage":         usage,
	})
	m.hub.Publish(run.sessionID, Event{
		TurnID:    run.turnID,
		Type:      "turn.completed",
		Payload:   payload,
		Timestamp: m.nowFn().UTC(),
	})
}

func (m *Manager) finishStopped(run *activeRun, budget, stepCount, maxSteps int) {
	reason := "user_stop"
	if v, ok := run.stopReason.Load().(string); ok && v != "" {
		reason = v
	}
	bgCtx := context.Background()
	_ = m.store.UpdateSessionStatus(bgCtx, run.sessionID, store.SessionIdle, store.PauseReasonNone, nil)
	m.releaseActiveRunMapping(run)
	lastPrompt := 0
	if sess, err := m.store.GetSession(bgCtx, run.sessionID); err == nil {
		lastPrompt = sess.LastPromptTokens
	}
	m.emitSessionStatus(run.sessionID, store.SessionIdle, store.PauseReasonNone, stepCount, maxSteps, lastPrompt, budget)

	payload, _ := json.Marshal(map[string]any{
		"turn_id": run.turnID,
		"reason":  reason,
	})
	m.hub.Publish(run.sessionID, Event{
		TurnID:    run.turnID,
		Type:      "turn.stopped",
		Payload:   payload,
		Timestamp: m.nowFn().UTC(),
	})
}

func (m *Manager) finishError(run *activeRun, code, msg string, retryable bool, stepCount, maxSteps, budget int) {
	run.finishCode = code
	run.finishText = msg
	bgCtx := context.Background()
	_ = m.store.UpdateSessionStatus(bgCtx, run.sessionID, store.SessionError, store.PauseReasonNone, nil)
	m.releaseActiveRunMapping(run)
	lastPrompt := 0
	if sess, err := m.store.GetSession(bgCtx, run.sessionID); err == nil {
		lastPrompt = sess.LastPromptTokens
	}
	m.emitSessionStatus(run.sessionID, store.SessionError, store.PauseReasonNone, stepCount, maxSteps, lastPrompt, budget)

	errPayload, _ := json.Marshal(map[string]any{
		"turn_id":   run.turnID,
		"code":      code,
		"message":   msg,
		"retryable": retryable,
	})
	m.hub.Publish(run.sessionID, Event{
		TurnID:    run.turnID,
		Type:      "error",
		Payload:   errPayload,
		Timestamp: m.nowFn().UTC(),
	})

	compPayload, _ := json.Marshal(map[string]any{
		"turn_id":       run.turnID,
		"finish_reason": "error",
		"step_count":    stepCount,
		"usage":         nil,
	})
	m.hub.Publish(run.sessionID, Event{
		TurnID:    run.turnID,
		Type:      "turn.completed",
		Payload:   compPayload,
		Timestamp: m.nowFn().UTC(),
	})
}
