package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

const (
	defaultKeepTailCount   = 6
	minKeepTailCount       = 2
	maxGroupPreviewBytes   = 4096
	maxEpisodicShardSuffix = 8
	tier1CollapseMinBytes  = 512
	tier1TargetBudgetRatio = 0.65
	// compactionSummaryMinToken is the floor for the summary budget; the ceiling
	// bounds it so one runaway summary cannot stall the sidecar. The effective
	// budget scales with the transcript (see summarizeGroups).
	compactionSummaryMinToken = 1024
	compactionSummaryMaxToken = 16384
	// maxCompactPayloadBytes bounds the Decision Model compaction request so very long
	// sessions cannot stall the sidecar; minCompactTurnBytes is the per-turn floor once
	// the budget is exhausted (oldest turns keep full preview budget).
	maxCompactPayloadBytes = 256 * 1024
	minCompactTurnBytes    = 256
)

type atomicGroup struct {
	firstSeq    int
	lastSeq     int
	primaryRole store.MessageRole
	messages    []store.Message
	pinned      bool
}

func buildAtomicGroups(
	msgs []store.Message,
	partsByMsg map[string][]store.MessagePart,
	keepTailCount int,
	allowTightTail bool,
) ([]atomicGroup, int) {
	if keepTailCount < minKeepTailCount {
		keepTailCount = minKeepTailCount
	}
	active := activeMessages(msgs)
	if len(active) == 0 {
		return nil, keepTailCount
	}

	groups := groupActiveMessages(active, partsByMsg)
	effTail := pinTailGroups(groups, keepTailCount, allowTightTail)
	return groups, effTail
}

func activeMessages(msgs []store.Message) []store.Message {
	active := make([]store.Message, 0, len(msgs))
	for _, m := range msgs {
		if m.CompactionState == store.CompactionActive {
			active = append(active, m)
		}
	}
	return active
}

func groupActiveMessages(active []store.Message, partsByMsg map[string][]store.MessagePart) []atomicGroup {
	groups := make([]atomicGroup, 0, len(active))
	for i := 0; i < len(active); {
		m := active[i]
		if m.Role == store.RoleAssistant && hasToolCallPart(partsByMsg[m.ID]) {
			grp := atomicGroup{
				firstSeq:    m.Seq,
				lastSeq:     m.Seq,
				primaryRole: store.RoleAssistant,
				messages:    []store.Message{m},
			}
			j := i + 1
			for j < len(active) && active[j].Role == store.RoleTool {
				grp.messages = append(grp.messages, active[j])
				grp.lastSeq = active[j].Seq
				j++
			}
			groups = append(groups, grp)
			i = j
			continue
		}
		groups = append(groups, atomicGroup{
			firstSeq:    m.Seq,
			lastSeq:     m.Seq,
			primaryRole: m.Role,
			messages:    []store.Message{m},
			pinned:      m.Role == store.RoleSystem,
		})
		i++
	}
	return groups
}

func pinTailGroups(groups []atomicGroup, keepTailCount int, allowTightTail bool) int {
	nonSysIndices := make([]int, 0, len(groups))
	for i := range groups {
		if !groups[i].pinned {
			nonSysIndices = append(nonSysIndices, i)
		}
	}
	effTail := keepTailCount
	if allowTightTail && len(nonSysIndices) >= 2 && effTail >= len(nonSysIndices) {
		effTail = len(nonSysIndices) - 1
	}
	pinStart := max(len(nonSysIndices)-effTail, 0)
	for _, idx := range nonSysIndices[pinStart:] {
		groups[idx].pinned = true
	}
	return effTail
}

func hasToolCallPart(parts []store.MessagePart) bool {
	for _, p := range parts {
		if p.Kind == store.PartToolCall {
			return true
		}
	}
	return false
}

// buildSummaryText merges tier-1 stubs or LLM/extractive summaries into the prior summary.
const (
	planSnapshotHeader   = "\n\n[Active Plan Snapshot]\n"
	maxPlanSnapshotBytes = 2048
)

func (m *Manager) appendPlanSnapshot(ctx context.Context, sessionID, summaryText string) string {
	plan, ok, err := m.store.GetSessionPlan(ctx, sessionID)
	if err != nil || !ok || len(plan.Items) == 0 {
		return summaryText
	}
	base := stripPlanSnapshot(summaryText)
	var sb strings.Builder
	sb.WriteString(planSnapshotHeader)
	if title := strings.TrimSpace(plan.Title); title != "" {
		fmt.Fprintf(&sb, "Plan: %s\n", title)
	}
	for _, it := range plan.Items {
		line := fmt.Sprintf("- [%s] %s: %s", it.Status, it.ID, it.Title)
		if note := strings.TrimSpace(it.Note); note != "" {
			line += " (" + note + ")"
		}
		line += "\n"
		if sb.Len()+len(line) > maxPlanSnapshotBytes {
			break
		}
		sb.WriteString(line)
	}
	return base + sb.String()
}

func stripPlanSnapshot(s string) string {
	if before, _, ok := strings.Cut(s, planSnapshotHeader); ok {
		return strings.TrimRight(before, "\n")
	}
	return s
}

func (m *Manager) buildSummaryText(
	ctx context.Context,
	sess store.Session,
	priorSummary string,
	summarizedGroups []atomicGroup,
	tier1Stubs []string,
	partsByMsg map[string][]store.MessagePart,
) string {
	if len(summarizedGroups) == 0 {
		return priorSummary
	}
	if len(tier1Stubs) > 0 {
		return mergeSummarySections(priorSummary, strings.Join(tier1Stubs, "\n"))
	}
	return m.summarizeGroups(ctx, sess, priorSummary, summarizedGroups, partsByMsg)
}

// buildNoopCompaction constructs a non-persisted noop compaction result whose CoversThroughSeq
// stays at the prior compaction's value so the UI never badges messages as summarized.
func (m *Manager) buildNoopCompaction(sess store.Session, priorSummary string, priorCovers, tokens int) store.Compaction {
	return store.Compaction{
		ID:               store.NewID(),
		SessionID:        sess.ID,
		CoversThroughSeq: priorCovers,
		SummaryText:      priorSummary,
		FallbackUsed:     false,
		ArchivedCount:    0,
		TokensBefore:     tokens,
		TokensAfter:      tokens,
		CreatedAt:        m.nowFn().UTC(),
	}
}

// compactSession runs atomic-group compaction with 16 MiB shard rotation and 2-tier no-sidecar fallback.
// The bool return reports a noop (nothing unpinned to fold): no compactions row is persisted and
// CoversThroughSeq stays at the prior compaction's value so the UI never badges messages as summarized.
func (m *Manager) compactSession(
	ctx context.Context,
	sess store.Session,
	keepTailCount int,
	trigger string,
	contextBudget int,
) (store.Compaction, bool, error) {
	if keepTailCount <= 0 {
		keepTailCount = defaultKeepTailCount
	}
	if contextBudget <= 0 {
		contextBudget = defaultContextBudget
	}

	msgs, partsByMsg, err := m.store.ListMessages(ctx, sess.ID)
	if err != nil {
		return store.Compaction{}, false, err
	}
	priorComp, hasPrior, err := m.store.LatestCompaction(ctx, sess.ID)
	if err != nil {
		return store.Compaction{}, false, err
	}
	priorSummary := ""
	if hasPrior {
		priorSummary = priorComp.SummaryText
	}

	allowTight := trigger == "manual" || trigger == "context_overflow"
	groups, effTail := buildAtomicGroups(msgs, partsByMsg, keepTailCount, allowTight)
	unpinned := unpinnedGroups(groups)
	tokensBefore := estimatePromptTokens(sess.LastPromptTokens, priorSummary, groups, partsByMsg)

	startPayload, _ := json.Marshal(map[string]any{
		"prompt_tokens":  tokensBefore,
		"context_budget": contextBudget,
		"trigger":        trigger,
	})
	m.hub.Publish(sess.ID, Event{Type: "compaction.started", Payload: startPayload, Timestamp: m.nowFn().UTC()})

	if len(unpinned) == 0 {
		noop := m.buildNoopCompaction(sess, priorSummary, priorComp.CoversThroughSeq, tokensBefore)
		m.emitCompactionCompleted(sess.ID, noop, true)
		return noop, true, nil
	}

	turns := buildCompactTurnInputs(groups, partsByMsg)
	compactResp, compactErr := m.callCompactWithShardRotation(ctx, sess, turns, effTail)
	if compactErr != nil {
		m.logger.Warn("compaction sidecar failed; deterministic fallback applied",
			"session_id", sess.ID, "trigger", trigger, "error", compactErr)
		m.emitWarning(sess.ID, "SIDECAR_COMPACT_FAILED",
			"Decision Model compaction failed; deterministic fallback reclaimed context instead.",
			map[string]any{"error": compactErr.Error()})
	} else if compactResp.FallbackUsed {
		m.logger.Warn("compaction sidecar degraded; deterministic fallback applied",
			"session_id", sess.ID, "trigger", trigger)
		m.emitWarning(sess.ID, "SIDECAR_COMPACT_FAILED",
			"Decision Model compaction reported degradation; deterministic fallback reclaimed context instead.",
			map[string]any{})
	}

	summarizedGroups, droppedGroups, tier1Stubs, fallbackUsed := selectCompactionTargets(
		groups, partsByMsg, compactResp, compactErr, tokensBefore, contextBudget,
	)

	summaryText := m.buildSummaryText(ctx, sess, priorSummary, summarizedGroups, tier1Stubs, partsByMsg)
	summaryText = m.appendPlanSnapshot(ctx, sess.ID, summaryText)

	summarizedIDs := collectGroupMessageIDs(summarizedGroups)
	droppedIDs := collectGroupMessageIDs(droppedGroups)
	coversSeq := maxCoversSeq(summarizedGroups, droppedGroups, priorComp.CoversThroughSeq)
	if coversSeq < 1 {
		coversSeq = max(lastActiveSeq(msgs), 1)
	}

	remainingGroups := filterRemainingGroups(groups, summarizedIDs, droppedIDs)
	tokensAfter := estimatePromptTokens(0, summaryText, remainingGroups, partsByMsg)

	// Minimum-savings guard: never persist a compaction whose replacement material (tier-1
	// stubs / new summary beyond the prior summary already in context) is not smaller than
	// the folded content (e.g. a verbose sidecar summary larger than the folded content, or
	// an extractive fallback equal to it). Report a noop instead so no phantom compactions
	// row, transcript badge, or token-meter increase is created.
	replacementBytes := len(summaryText) - len(priorSummary)
	replacementBytes = max(replacementBytes, 0)
	foldedBytes := foldedGroupBytes(summarizedGroups, partsByMsg) + foldedGroupBytes(droppedGroups, partsByMsg)
	if foldedBytes <= replacementBytes {
		noSavings := m.buildNoopCompaction(sess, priorSummary, priorComp.CoversThroughSeq, tokensBefore)
		m.logger.Warn("compaction skipped: no token savings",
			"session_id", sess.ID, "trigger", trigger,
			"tokens_before", tokensBefore, "tokens_after", tokensAfter,
			"folded_bytes", foldedBytes, "replacement_bytes", replacementBytes)
		m.emitCompactionCompleted(sess.ID, noSavings, true)
		return noSavings, true, nil
	}

	committed, err := m.store.CommitCompaction(ctx, sess.ID, summarizedIDs, droppedIDs, store.Compaction{
		SessionID:        sess.ID,
		CoversThroughSeq: coversSeq,
		SummaryText:      summaryText,
		FallbackUsed:     fallbackUsed,
		ArchivedCount:    compactResp.ArchivedCount,
		TokensBefore:     tokensBefore,
		TokensAfter:      tokensAfter,
	})
	if err != nil {
		return store.Compaction{}, false, err
	}
	m.clearLatchedEffort(sess.ID)
	m.emitCompactionCompleted(sess.ID, committed, false)
	return committed, false, nil
}

func (m *Manager) callCompactWithShardRotation(
	ctx context.Context,
	sess store.Session,
	turns []engine.CompactTurnInput,
	keepTailCount int,
) (engine.CompactResponse, error) {
	if m.engine == nil {
		return engine.CompactResponse{FallbackUsed: true}, nil
	}
	shard := sess.QwgSessionID
	if shard == "" {
		shard = sess.ID
	}
	req := engine.CompactRequest{
		Turns:              turns,
		KeepTailCount:      keepTailCount,
		DropConfidenceRail: 0.70,
		ArchiveSessionID:   &shard,
	}
	resp, err := m.engine.Compact(ctx, req)
	if err != nil {
		return engine.CompactResponse{FallbackUsed: true}, err
	}
	if !resp.EpisodicRejected400 {
		return resp, nil
	}

	// Spec 02 §4.5: rotate <id>_e2..<id>_e8 once on 16 MiB episodic 400.
	if nextShard, ok := nextEpisodicShard(sess.ID, shard); ok {
		if uErr := m.store.UpdateSessionQwgSessionID(ctx, sess.ID, nextShard); uErr == nil {
			req.ArchiveSessionID = &nextShard
			resp, err = m.engine.Compact(ctx, req)
			if err == nil && !resp.EpisodicRejected400 {
				return resp, nil
			}
		}
	}

	// Final retry without episodic archive_session_id; emit EPISODIC_CAP_REACHED warning.
	m.emitWarning(sess.ID, "EPISODIC_CAP_REACHED", "Episodic archive reached 16 MiB shard cap; continuing compaction without archival.", map[string]any{
		"qwg_session_id": shard,
	})
	req.ArchiveSessionID = nil
	resp, err = m.engine.Compact(ctx, req)
	if err != nil {
		return engine.CompactResponse{FallbackUsed: true}, err
	}
	return resp, nil
}

func selectCompactionTargets(
	groups []atomicGroup,
	partsByMsg map[string][]store.MessagePart,
	resp engine.CompactResponse,
	compactErr error,
	tokensBefore, contextBudget int,
) (summarized, dropped []atomicGroup, tier1Stubs []string, fallbackUsed bool) {
	if compactErr == nil && !resp.FallbackUsed && len(resp.Decisions) > 0 {
		summarized, dropped = applySidecarDecisions(groups, resp.Decisions)
		if len(summarized) > 0 || len(dropped) > 0 {
			return summarized, dropped, nil, false
		}
	}

	// Deterministic 2-tier no-sidecar fallback (Spec 02 §4.5).
	unpinned := unpinnedGroups(groups)
	targetTokens := int(float64(contextBudget) * tier1TargetBudgetRatio)

	// Tier 1: zero-LLM collapse of oldest unpinned tool-heavy (>512 B) groups to blob pointer stubs.
	estTokens := tokensBefore
	var t1Groups []atomicGroup
	var stubs []string
	for _, g := range unpinned {
		stub, savedBytes := buildTier1ToolStub(g, partsByMsg)
		if savedBytes == 0 {
			continue
		}
		t1Groups = append(t1Groups, g)
		stubs = append(stubs, stub)
		estTokens -= savedBytes / 4
		if estTokens < targetTokens {
			return t1Groups, nil, stubs, true
		}
	}

	// Tier 2: mark oldest 50% of unpinned atomic groups (at least 1) as summarized.
	half := max(len(unpinned)/2, 1)
	return unpinned[:half], nil, nil, true
}

func applySidecarDecisions(groups []atomicGroup, decisions []engine.CompactDecision) (summarized, dropped []atomicGroup) {
	byFirstSeq := make(map[int]string, len(decisions))
	for _, d := range decisions {
		byFirstSeq[d.Index] = strings.ToLower(strings.TrimSpace(d.Action))
	}
	for _, g := range groups {
		if g.pinned {
			continue
		}
		switch byFirstSeq[g.firstSeq] {
		case "drop":
			dropped = append(dropped, g)
		case "summarize":
			summarized = append(summarized, g)
		}
	}
	return summarized, dropped
}

func buildTier1ToolStub(g atomicGroup, partsByMsg map[string][]store.MessagePart) (string, int) {
	var stubs []string
	savedBytes := 0
	for _, msg := range g.messages {
		if msg.Role != store.RoleTool {
			continue
		}
		for _, part := range partsByMsg[msg.ID] {
			body := ""
			if part.TextBody != nil {
				body = *part.TextBody
			}
			if len(body) <= tier1CollapseMinBytes {
				continue
			}
			toolName, blobRef := extractToolResultMeta(part.PayloadJSON)
			stub := fmt.Sprintf("[compacted tool_output: seq=%d tool=%s blob=%s bytes=%d]", msg.Seq, toolName, blobRef, len(body))
			stubs = append(stubs, stub)
			savedBytes += len(body) - len(stub)
		}
	}
	if savedBytes <= 0 {
		return "", 0
	}
	return strings.Join(stubs, "\n"), savedBytes
}

func (m *Manager) summarizeGroups(
	ctx context.Context,
	sess store.Session,
	priorSummary string,
	groups []atomicGroup,
	partsByMsg map[string][]store.MessagePart,
) string {
	var transcript strings.Builder
	if priorSummary != "" {
		transcript.WriteString("Previous summary:\n")
		transcript.WriteString(priorSummary)
		transcript.WriteString("\n\nNew messages to fold in:\n")
	}
	for _, g := range groups {
		transcript.WriteString(renderGroupPreview(g, partsByMsg, maxGroupPreviewBytes))
		transcript.WriteString("\n")
	}

	if m.engine != nil {
		// Scale the summary budget with the transcript so long histories are not
		// truncated mid-sentence — a truncated briefing is amnesia for the next turn.
		estTokens := len(transcript.String()) / 4
		budgetTok := max(compactionSummaryMinToken, min(compactionSummaryMaxToken, estTokens/2))
		messages := []engine.ChatMessage{
			{
				Role:    "system",
				Content: "Summarize the prior engineering transcript as a concise plain-text briefing for an agent continuing the task. Preserve verbatim: file paths, git SHAs, command exit codes, errors and their resolutions, decisions made, and open tasks. Large tool outputs appear as blob-pointer stubs; do not attempt to reproduce them. Never emit tool calls, function-call markup, or serialized payloads; respond with plain prose only. Use short sections: Key facts; Decisions; Files and commands; Errors; Open tasks.",
			},
			{
				Role:    "user",
				Content: transcript.String(),
			},
		}
		if text, ok := m.summarizeWithRetry(ctx, sess, messages, budgetTok); ok {
			return text
		}
	}

	return buildExtractiveSummary(priorSummary, groups, partsByMsg)
}

// summarizeWithRetry runs one summary attempt and retries once with double the
// token budget when the model hits the ceiling, so a long briefing survives
// intact. It returns the trimmed summary text; ok=false means no usable
// summary was produced (caller falls back to the extractive summary).
func (m *Manager) summarizeWithRetry(ctx context.Context, sess store.Session, messages []engine.ChatMessage, budgetTok int) (string, bool) {
	runChat := func(maxTok int) (string, string, error) {
		var out strings.Builder
		var finish string
		err := m.engine.StreamChat(ctx, engine.ChatRequest{
			Model:       stringValue(sess.ModelID),
			Messages:    messages,
			Stream:      false,
			MaxTokens:   &maxTok,
			CachePrompt: false,
			SessionID:   sess.QwgSessionID,
		}, func(ch engine.ChatChunk) error {
			out.WriteString(ch.TextDelta)
			if ch.FinishReason != "" {
				finish = ch.FinishReason
			}
			return nil
		})
		return out.String(), finish, err
	}
	text, finish, err := runChat(budgetTok)
	if err != nil || strings.TrimSpace(text) == "" {
		return "", false
	}
	if isTruncatedFinish(finish) && budgetTok < compactionSummaryMaxToken {
		retryTok := min(budgetTok*2, compactionSummaryMaxToken)
		text2, finish2, err2 := runChat(retryTok)
		if err2 == nil && strings.TrimSpace(text2) != "" {
			if isTruncatedFinish(finish2) {
				m.logger.Warn("compaction summary reached the token ceiling despite retry", "session_id", sess.ID, "max_tokens", retryTok)
			}
			if isToolCallMarkup(text2) {
				m.logger.Warn("compaction summary rejected: tool-call markup in summarizer output", "session_id", sess.ID)
				return "", false
			}
			return strings.TrimSpace(text2), true
		}
	}
	if isToolCallMarkup(text) {
		m.logger.Warn("compaction summary rejected: tool-call markup in summarizer output", "session_id", sess.ID)
		return "", false
	}
	if isTruncatedFinish(finish) {
		m.logger.Warn("compaction summary reached the token ceiling", "session_id", sess.ID, "max_tokens", budgetTok)
	}
	return strings.TrimSpace(text), true
}

// isTruncatedFinish reports whether a finish reason means the model stopped because
// it hit the max_tokens ceiling (OpenAI "length", Anthropic "max_tokens").
func isTruncatedFinish(finish string) bool {
	return finish == "length" || finish == "max_tokens"
}

func buildExtractiveSummary(priorSummary string, groups []atomicGroup, partsByMsg map[string][]store.MessagePart) string {
	var lines []string
	for _, g := range groups {
		preview := strings.TrimSpace(renderGroupPreview(g, partsByMsg, 320))
		if preview != "" {
			lines = append(lines, fmt.Sprintf("- [seq %d-%d] %s", g.firstSeq, g.lastSeq, preview))
		}
	}
	return mergeSummarySections(priorSummary, strings.Join(lines, "\n"))
}

func mergeSummarySections(prior, addition string) string {
	p := strings.TrimSpace(prior)
	a := strings.TrimSpace(addition)
	if p == "" {
		return a
	}
	if a == "" {
		return p
	}
	return p + "\n\n" + a
}

func buildCompactTurnInputs(groups []atomicGroup, partsByMsg map[string][]store.MessagePart) []engine.CompactTurnInput {
	out := make([]engine.CompactTurnInput, 0, len(groups))
	for _, g := range groups {
		out = append(out, engine.CompactTurnInput{
			Index:  g.firstSeq,
			Role:   string(g.primaryRole),
			Text:   renderGroupPreview(g, partsByMsg, maxGroupPreviewBytes),
			Pinned: g.pinned,
		})
	}
	capCompactTurnPayload(out)
	return out
}

// capCompactTurnPayload bounds the total Decision Model request size. Oldest turns keep
// full preview budget (they are the primary compaction candidates); once the cumulative
// budget is exhausted, newer turn previews are truncated to a small floor so the sidecar
// call stays fast even for very long sessions.
func capCompactTurnPayload(turns []engine.CompactTurnInput) {
	remaining := maxCompactPayloadBytes
	for i := range turns {
		if len(turns[i].Text) > remaining {
			turns[i].Text = truncateUTF8Bytes(turns[i].Text, max(remaining, minCompactTurnBytes))
		}
		remaining -= min(len(turns[i].Text), remaining)
	}
}

// renderGroupPreview renders a bounded preview of an atomic group for the Decision Model
// compaction request and the summarizer transcript. Tool result bodies larger than
// tier1CollapseMinBytes are replaced by compact blob-pointer stubs (tool compaction: verbose
// outputs are the least information-dense context, and the full bytes stay retrievable from
// the blob store), keeping sidecar payloads small and decisions focused on prose.
func renderGroupPreview(g atomicGroup, partsByMsg map[string][]store.MessagePart, limitBytes int) string {
	var sb strings.Builder
	for _, msg := range g.messages {
		sb.WriteString(string(msg.Role))
		sb.WriteString(": ")
		for _, p := range partsByMsg[msg.ID] {
			appendPreviewPart(&sb, msg, p)
		}
		sb.WriteString("\n")
		if sb.Len() >= limitBytes {
			break
		}
	}
	s := strings.TrimSpace(sb.String())
	if len(s) <= limitBytes {
		return s
	}
	return truncateUTF8Bytes(s, limitBytes)
}

func appendPreviewPart(sb *strings.Builder, msg store.Message, p store.MessagePart) {
	if msg.Role == store.RoleTool && p.TextBody != nil && len(*p.TextBody) > tier1CollapseMinBytes {
		toolName, blobRef := extractToolResultMeta(p.PayloadJSON)
		fmt.Fprintf(sb, "[compacted tool_output: seq=%d tool=%s blob=%s bytes=%d] ", msg.Seq, toolName, blobRef, len(*p.TextBody))
		return
	}
	if p.Kind == store.PartReasoning && p.TextBody != nil && isDegenerateReasoning(*p.TextBody) {
		sb.WriteString(sanitizeLoopingReasoning(*p.TextBody))
		sb.WriteString(" ")
		return
	}
	if p.Kind == store.PartToolCall && p.PayloadJSON != nil {
		sb.WriteString(renderToolCallPreview(*p.PayloadJSON))
		sb.WriteString(" ")
		return
	}
	if p.TextBody != nil && *p.TextBody != "" {
		sb.WriteString(*p.TextBody)
		sb.WriteString(" ")
	} else if p.PayloadJSON != nil && *p.PayloadJSON != "" {
		sb.WriteString(*p.PayloadJSON)
		sb.WriteString(" ")
	}
}

// toolCallPreviewArgBytes bounds the argument excerpt embedded in a tool-call
// preview stub so machine-oriented payloads stay compact in compaction transcripts.
const toolCallPreviewArgBytes = 160

// renderToolCallPreview renders a compact prose-safe stub for a tool_call part
// (tool name plus a bounded argument excerpt). Raw serialized payloads must never
// enter the Decision Model compaction transcript or the summarizer briefing: they
// saturate the context and can prime the summarizer into echoing tool-call markup.
func renderToolCallPreview(payload string) string {
	var tc struct {
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	if err := json.Unmarshal([]byte(payload), &tc); err != nil || strings.TrimSpace(tc.Function.Name) == "" {
		return "[tool_call]"
	}
	args := strings.TrimSpace(tc.Function.Arguments)
	if len(args) > toolCallPreviewArgBytes {
		args = truncateUTF8Bytes(args, toolCallPreviewArgBytes) + "…"
	}
	return fmt.Sprintf("[tool_call: %s(%s)]", tc.Function.Name, args)
}

// isToolCallMarkup reports whether summarizer output is raw tool-call markup
// (function/parameter tags) rather than prose. Such output is rejected so the
// caller falls back to the extractive summary instead of persisting machine-
// oriented garbage as the compaction briefing (Spec 02 §4.5).
func isToolCallMarkup(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "<function=") ||
		strings.Contains(lower, "<parameter=") ||
		strings.Contains(lower, "</function>")
}

func estimatePromptTokens(reported int, summary string, groups []atomicGroup, partsByMsg map[string][]store.MessagePart) int {
	if reported > 0 {
		return reported
	}
	totalBytes := len(summary)
	for _, g := range groups {
		for _, msg := range g.messages {
			for _, p := range partsByMsg[msg.ID] {
				if p.TextBody != nil {
					if p.Kind == store.PartReasoning && isDegenerateReasoning(*p.TextBody) {
						totalBytes += len(sanitizeLoopingReasoning(*p.TextBody))
					} else {
						totalBytes += len(*p.TextBody)
					}
				}
				if p.PayloadJSON != nil {
					totalBytes += len(*p.PayloadJSON)
				}
			}
		}
	}
	return max(totalBytes/4, 1)
}

func nextEpisodicShard(sessionID, current string) (string, bool) {
	if current == "" || current == sessionID {
		return fmt.Sprintf("%s_e2", sessionID), true
	}
	prefix := sessionID + "_e"
	if after, ok := strings.CutPrefix(current, prefix); ok {
		n, err := strconv.Atoi(after)
		if err == nil && n >= 2 && n < maxEpisodicShardSuffix {
			return fmt.Sprintf("%s_e%d", sessionID, n+1), true
		}
	}
	return "", false
}

// EpisodicShardIDs returns all session-owned episodic archive IDs (<id>, <id>_e2..N) up to current.
func EpisodicShardIDs(sessionID, current string) []string {
	if sessionID == "" {
		return nil
	}
	shards := []string{sessionID}
	prefix := sessionID + "_e"
	if after, ok := strings.CutPrefix(current, prefix); ok {
		if n, err := strconv.Atoi(after); err == nil && n >= 2 {
			if n > maxEpisodicShardSuffix {
				n = maxEpisodicShardSuffix
			}
			for i := 2; i <= n; i++ {
				shards = append(shards, fmt.Sprintf("%s_e%d", sessionID, i))
			}
		}
	}
	return shards
}

func unpinnedGroups(groups []atomicGroup) []atomicGroup {
	out := make([]atomicGroup, 0, len(groups))
	for _, g := range groups {
		if !g.pinned {
			out = append(out, g)
		}
	}
	return out
}

func collectGroupMessageIDs(groups []atomicGroup) []string {
	var ids []string
	for _, g := range groups {
		for _, m := range g.messages {
			ids = append(ids, m.ID)
		}
	}
	return ids
}

// foldedGroupBytes sums the text-body bytes of the messages in the given groups (the
// content removed from the prompt when those groups are summarized or dropped).
func foldedGroupBytes(groups []atomicGroup, partsByMsg map[string][]store.MessagePart) int {
	total := 0
	for _, g := range groups {
		for _, m := range g.messages {
			for _, p := range partsByMsg[m.ID] {
				if p.TextBody != nil {
					total += len(*p.TextBody)
				}
			}
		}
	}
	return total
}

func filterRemainingGroups(groups []atomicGroup, summarizedIDs, droppedIDs []string) []atomicGroup {
	removed := make(map[string]struct{}, len(summarizedIDs)+len(droppedIDs))
	for _, id := range summarizedIDs {
		removed[id] = struct{}{}
	}
	for _, id := range droppedIDs {
		removed[id] = struct{}{}
	}
	out := make([]atomicGroup, 0, len(groups))
	for _, g := range groups {
		if len(g.messages) > 0 {
			if _, ok := removed[g.messages[0].ID]; ok {
				continue
			}
		}
		out = append(out, g)
	}
	return out
}

func maxCoversSeq(summarized, dropped []atomicGroup, priorSeq int) int {
	seq := priorSeq
	for _, g := range summarized {
		if g.lastSeq > seq {
			seq = g.lastSeq
		}
	}
	for _, g := range dropped {
		if g.lastSeq > seq {
			seq = g.lastSeq
		}
	}
	return seq
}

func lastActiveSeq(msgs []store.Message) int {
	maxSeq := 0
	for _, m := range msgs {
		if m.CompactionState == store.CompactionActive && m.Seq > maxSeq {
			maxSeq = m.Seq
		}
	}
	return maxSeq
}

func extractToolResultMeta(payloadJSON *string) (toolName, blobRef string) {
	toolName = "tool"
	blobRef = "inline"
	if payloadJSON == nil || *payloadJSON == "" {
		return toolName, blobRef
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(*payloadJSON), &m); err != nil {
		return toolName, blobRef
	}
	if name, ok := m["tool_name"].(string); ok && name != "" {
		toolName = name
	}
	if blob, ok := m["output_blob_id"].(string); ok && blob != "" {
		blobRef = blob
	}
	return toolName, blobRef
}

func (m *Manager) emitCompactionCompleted(sessionID string, c store.Compaction, noop bool) {
	payload, _ := json.Marshal(map[string]any{
		"compaction":           ToCompactionDTO(c),
		"prompt_tokens_before": c.TokensBefore,
		"prompt_tokens_after":  c.TokensAfter,
		"fallback_used":        c.FallbackUsed,
		"archived_count":       c.ArchivedCount,
		"noop":                 noop,
	})
	m.hub.Publish(sessionID, Event{
		Type:      "compaction.completed",
		Payload:   payload,
		Timestamp: m.nowFn().UTC(),
	})
}
