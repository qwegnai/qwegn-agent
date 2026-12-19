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
	defaultKeepTailCount      = 6
	minKeepTailCount          = 2
	maxGroupPreviewBytes      = 4096
	maxEpisodicShardSuffix    = 8
	tier1CollapseMinBytes     = 512
	tier1TargetBudgetRatio    = 0.65
	compactionSummaryMaxToken = 1024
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

// compactSession runs atomic-group compaction with 16 MiB shard rotation and 2-tier no-sidecar fallback.
func (m *Manager) compactSession(
	ctx context.Context,
	sess store.Session,
	keepTailCount int,
	trigger string,
	contextBudget int,
) (store.Compaction, error) {
	if keepTailCount <= 0 {
		keepTailCount = defaultKeepTailCount
	}
	if contextBudget <= 0 {
		contextBudget = defaultContextBudget
	}

	msgs, partsByMsg, err := m.store.ListMessages(ctx, sess.ID)
	if err != nil {
		return store.Compaction{}, err
	}
	priorComp, hasPrior, err := m.store.LatestCompaction(ctx, sess.ID)
	if err != nil {
		return store.Compaction{}, err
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
		noop := store.Compaction{
			ID:               store.NewID(),
			SessionID:        sess.ID,
			CoversThroughSeq: max(lastActiveSeq(msgs), 1),
			SummaryText:      priorSummary,
			FallbackUsed:     false,
			ArchivedCount:    0,
			TokensBefore:     tokensBefore,
			TokensAfter:      tokensBefore,
			CreatedAt:        m.nowFn().UTC(),
		}
		m.emitCompactionCompleted(sess.ID, noop)
		return noop, nil
	}

	turns := buildCompactTurnInputs(groups, partsByMsg)
	compactResp, compactErr := m.callCompactWithShardRotation(ctx, sess, turns, effTail)

	summarizedGroups, droppedGroups, tier1Stubs, fallbackUsed := selectCompactionTargets(
		groups, partsByMsg, compactResp, compactErr, tokensBefore, contextBudget,
	)

	summaryText := priorSummary
	if len(tier1Stubs) > 0 && len(summarizedGroups) > 0 {
		summaryText = mergeSummarySections(priorSummary, strings.Join(tier1Stubs, "\n"))
	} else if len(summarizedGroups) > 0 {
		summaryText = m.summarizeGroups(ctx, sess, priorSummary, summarizedGroups, partsByMsg)
	}

	summarizedIDs := collectGroupMessageIDs(summarizedGroups)
	droppedIDs := collectGroupMessageIDs(droppedGroups)
	coversSeq := maxCoversSeq(summarizedGroups, droppedGroups, priorComp.CoversThroughSeq)
	if coversSeq < 1 {
		coversSeq = max(lastActiveSeq(msgs), 1)
	}

	remainingGroups := filterRemainingGroups(groups, summarizedIDs, droppedIDs)
	tokensAfter := estimatePromptTokens(0, summaryText, remainingGroups, partsByMsg)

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
		return store.Compaction{}, err
	}
	m.clearLatchedEffort(sess.ID)
	m.emitCompactionCompleted(sess.ID, committed)
	return committed, nil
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
		maxTok := compactionSummaryMaxToken
		var out strings.Builder
		err := m.engine.StreamChat(ctx, engine.ChatRequest{
			Model: stringValue(sess.ModelID),
			Messages: []engine.ChatMessage{
				{
					Role:    "system",
					Content: "Summarize the prior engineering transcript concisely in plain text. Preserve file paths, git SHAs, command exit codes, errors, decisions, and open tasks.",
				},
				{
					Role:    "user",
					Content: transcript.String(),
				},
			},
			Stream:      false,
			MaxTokens:   &maxTok,
			CachePrompt: false,
			SessionID:   sess.QwgSessionID,
		}, func(ch engine.ChatChunk) error {
			out.WriteString(ch.TextDelta)
			return nil
		})
		if err == nil && strings.TrimSpace(out.String()) != "" {
			return strings.TrimSpace(out.String())
		}
	}

	return buildExtractiveSummary(priorSummary, groups, partsByMsg)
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
	return out
}

func renderGroupPreview(g atomicGroup, partsByMsg map[string][]store.MessagePart, limitBytes int) string {
	var sb strings.Builder
	for _, msg := range g.messages {
		sb.WriteString(string(msg.Role))
		sb.WriteString(": ")
		for _, p := range partsByMsg[msg.ID] {
			if p.TextBody != nil && *p.TextBody != "" {
				sb.WriteString(*p.TextBody)
				sb.WriteString(" ")
			} else if p.PayloadJSON != nil && *p.PayloadJSON != "" {
				sb.WriteString(*p.PayloadJSON)
				sb.WriteString(" ")
			}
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

func estimatePromptTokens(reported int, summary string, groups []atomicGroup, partsByMsg map[string][]store.MessagePart) int {
	if reported > 0 {
		return reported
	}
	totalBytes := len(summary)
	for _, g := range groups {
		for _, msg := range g.messages {
			for _, p := range partsByMsg[msg.ID] {
				if p.TextBody != nil {
					totalBytes += len(*p.TextBody)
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

func (m *Manager) emitCompactionCompleted(sessionID string, c store.Compaction) {
	payload, _ := json.Marshal(map[string]any{
		"compaction":           ToCompactionDTO(c),
		"prompt_tokens_before": c.TokensBefore,
		"prompt_tokens_after":  c.TokensAfter,
		"fallback_used":        c.FallbackUsed,
		"archived_count":       c.ArchivedCount,
	})
	m.hub.Publish(sessionID, Event{
		Type:      "compaction.completed",
		Payload:   payload,
		Timestamp: m.nowFn().UTC(),
	})
}
