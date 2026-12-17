package loop

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
)

const (
	toolOutputThrottleInterval = 50 * time.Millisecond // <= 20 Hz
	toolOutputMaxChunkBytes    = 4096
	defaultAgentMaxTokens      = 16384
	minAgentMaxTokens          = 256
	defaultAgentSystemPrompt   = "You are Qwegn Agent, an autonomous local engineering assistant operating inside a workspace-jailed macOS sandbox."
)

type assembledAssistant struct {
	reasoning    string
	content      string
	toolCalls    []engine.ToolCall
	finishReason string
	usage        *engine.ChatUsage
	requestID    string
}

func (m *Manager) executeTurn(turnCtx context.Context, run *activeRun, userGoal string, maxSteps int) {
	defer m.cleanupActiveRun(run)

	settings := m.settings.Get()
	maxSteps, maxConsecErrors := resolveTurnLimits(settings, maxSteps)
	budget := m.probeContextBudget(turnCtx)
	consecToolErrors := 0
	var lastUsage *engine.ChatUsage

	for step := 1; step <= maxSteps; step++ {
		if turnCtx.Err() != nil {
			m.finishStopped(run, budget, step, maxSteps)
			return
		}
		resetRunStep(run, step)

		sess, err := m.store.GetSession(turnCtx, run.sessionID)
		if err != nil {
			m.finishError(run, "STORE_ERROR", err.Error(), false, step, maxSteps, budget)
			return
		}
		m.emitSessionStatus(sess.ID, store.SessionRunning, store.PauseReasonNone, step, maxSteps, sess.LastPromptTokens, budget)

		assembled, err := m.runLLMStepWithOverflowRetry(turnCtx, run, sess, settings, budget)
		if err != nil {
			m.handleStepStreamError(turnCtx, run, err, step, maxSteps, budget)
			return
		}
		if assembled.usage != nil {
			lastUsage = assembled.usage
		}

		assistantMsg, err := m.persistAssistantMessage(turnCtx, run, sess.ID, assembled)
		if err != nil {
			m.finishError(run, "STORE_ERROR", err.Error(), false, step, maxSteps, budget)
			return
		}
		if len(assembled.toolCalls) == 0 {
			finishReason := assembled.finishReason
			if finishReason == "" {
				finishReason = "stop"
			}
			m.finishCompleted(run, store.SessionIdle, store.PauseReasonNone, finishReason, step, maxSteps, budget, lastUsage)
			return
		}

		if paused, stopped := m.runStepTools(turnCtx, run, sess, assistantMsg.ID, userGoal, step, maxSteps, budget, maxConsecErrors, assembled.toolCalls, &consecToolErrors); stopped {
			m.finishStopped(run, budget, step, maxSteps)
			return
		} else if paused {
			m.finishCompleted(run, store.SessionPaused, store.PauseReasonRepeatedToolErrors, "repeated_tool_errors", step, maxSteps, budget, lastUsage)
			return
		}
		m.maybeAutoCompact(turnCtx, run.sessionID, budget)
	}

	m.finishCompleted(run, store.SessionPaused, store.PauseReasonMaxSteps, "max_steps", maxSteps, maxSteps, budget, lastUsage)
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
	}
	m.mu.Unlock()
}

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

func (m *Manager) maybeAutoCompact(ctx context.Context, sessionID string, budget int) {
	refreshed, err := m.store.GetSession(ctx, sessionID)
	if err != nil {
		return
	}
	ratio := m.settings.Get().Ergonomic.CompactionThresholdRatio
	if ratio <= 0 {
		ratio = config.DefaultCompactionThresholdRatio
	}
	threshold := int(float64(budget) * ratio)
	if refreshed.LastPromptTokens >= threshold && threshold > 0 {
		if _, cErr := m.compactSession(ctx, refreshed, defaultKeepTailCount, "auto_75pct", budget); cErr != nil {
			m.logger.Warn("auto-compaction failed", "session_id", refreshed.ID, "error", cErr)
		}
	}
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
		if _, cErr := m.compactSession(ctx, sess, defaultKeepTailCount, "context_overflow", budget); cErr == nil {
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

func (m *Manager) streamOneAssistantStep(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	settings config.Settings,
	budget int,
) (assembledAssistant, error) {
	chatMsgs, appendMCPBridge, err := m.buildChatMessages(ctx, sess, settings)
	if err != nil {
		return assembledAssistant{}, err
	}

	temp, effort := ParseSessionParams(sess.ParamsJSON)
	if temp == nil {
		temp = settings.Ergonomic.DefaultTemperature
	}
	if effort == "" {
		effort = settings.Ergonomic.DefaultReasoningEffort
	}

	turnTools := m.tools.FrozenDefinitions()
	if ResolveSessionWebEnabled(sess.ParamsJSON, settings) {
		turnTools = append(turnTools, tools.WebToolDefs()...)
	}
	if appendMCPBridge {
		turnTools = append(turnTools, tools.CallMCPToolDef())
	}

	maxTok := resolveStepMaxTokens(sess.ParamsJSON, budget)
	req := engine.ChatRequest{
		Model:             stringValue(sess.ModelID),
		Messages:          chatMsgs,
		Tools:             turnTools,
		Stream:            true,
		Temperature:       temp,
		MaxTokens:         &maxTok,
		ReasoningEffort:   effort,
		CachePrompt:       true,
		CacheSalt:         sess.CacheSalt,
		SessionID:         sess.QwgSessionID,
		ParallelToolCalls: true,
		RequestID:         "req_" + store.NewID(),
	}

	var (
		out     assembledAssistant
		tcByIdx = make(map[int]*engine.ToolCall)
		textBuf strings.Builder
		reasBuf strings.Builder
	)

	err = m.engine.StreamChat(ctx, req, func(ch engine.ChatChunk) error {
		if ch.RequestID != "" {
			out.requestID = ch.RequestID
		}
		if ch.ReasoningDelta != "" {
			reasBuf.WriteString(ch.ReasoningDelta)
			run.mu.Lock()
			run.reasoning.WriteString(ch.ReasoningDelta)
			run.mu.Unlock()
			m.emitAssistantDelta(run, "reasoning", ch.ReasoningDelta)
		}
		if ch.TextDelta != "" {
			textBuf.WriteString(ch.TextDelta)
			run.mu.Lock()
			run.content.WriteString(ch.TextDelta)
			run.mu.Unlock()
			m.emitAssistantDelta(run, "content", ch.TextDelta)
		}
		mergeToolCallDeltas(tcByIdx, ch.ToolCallDeltas)
		if ch.FinishReason != "" {
			out.finishReason = ch.FinishReason
		}
		if ch.Usage != nil {
			u := *ch.Usage
			out.usage = &u
		}
		return nil
	})
	if err != nil {
		return assembledAssistant{}, err
	}

	out.reasoning = reasBuf.String()
	out.content = textBuf.String()
	out.toolCalls = finalizeToolCalls(tcByIdx)
	return out, nil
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

func (m *Manager) buildChatMessages(
	ctx context.Context,
	sess store.Session,
	settings config.Settings,
) ([]engine.ChatMessage, bool, error) {
	msgs, partsByMsg, err := m.store.ListMessages(ctx, sess.ID)
	if err != nil {
		return nil, false, err
	}
	comp, hasComp, err := m.store.LatestCompaction(ctx, sess.ID)
	if err != nil {
		return nil, false, err
	}

	sysPrompt := resolveSystemPrompt(sess.PresetID, sess.SystemPrompt, settings.Ergonomic.DefaultSystemPrompt, comp.SummaryText, hasComp)
	out := []engine.ChatMessage{{Role: "system", Content: sysPrompt}}
	appendMCPBridge := false
	for _, msg := range msgs {
		if msg.CompactionState != store.CompactionActive {
			continue
		}
		if msg.Role == store.RoleUser {
			_, usesMCP := extractInjectedContext(partsByMsg[msg.ID])
			if usesMCP {
				appendMCPBridge = true
			}
		}
		if cm, ok := m.buildOneChatMessage(ctx, msg, partsByMsg[msg.ID]); ok {
			out = append(out, cm)
		}
	}
	return out, appendMCPBridge, nil
}

func resolveSystemPrompt(presetID, sessPrompt, defaultPrompt, compSummary string, hasComp bool) string {
	var sysPrompt string
	if strings.TrimSpace(presetID) != "" {
		sysPrompt = config.ResolveSystemPrompt(presetID, sessPrompt)
	} else {
		sysPrompt = strings.TrimSpace(sessPrompt)
		if sysPrompt == "" {
			sysPrompt = strings.TrimSpace(defaultPrompt)
		}
		if sysPrompt == "" {
			sysPrompt = defaultAgentSystemPrompt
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

func buildAssistantChatMessage(parts []store.MessagePart) engine.ChatMessage {
	var text strings.Builder
	var toolCalls []engine.ToolCall
	for _, p := range parts {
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
	return engine.ChatMessage{Role: "assistant", Content: text.String(), ToolCalls: toolCalls}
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
