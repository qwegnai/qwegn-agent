package loop

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

const (
	maxInlineGlobalSkills    = 25
	maxSystemPromptSkills    = 40
	maxShortlistCatalog      = 120
	maxSidecarSelectedSkills = 5
)

// SkillSelector shortlists global skills via Qwegn Decision Sidecar (POST /v1/cognitive/skills).
type SkillSelector interface {
	SelectSkills(ctx context.Context, req engine.SkillSelectRequest) (engine.SkillSelectResponse, error)
}

func splitDiscoveredSkills(entries []config.SkillEntry) (core, global []config.SkillEntry) {
	for _, e := range entries {
		if e.Source == config.SkillSourceGlobal {
			global = append(global, e)
		} else {
			core = append(core, e)
		}
	}
	return core, global
}

type sessionSkillState struct {
	workspacePath      string
	compactionID       string
	baselineSection    string
	baselineHasSkills  bool
	lastNotifiedSkills []config.SkillEntry
	latestSkills       []config.SkillEntry
	pendingDelta       string
}

func (m *Manager) resolveSessionSkillsBaseline(sess store.Session, compactionID string) (section string, hasLoadSkill bool) {
	entries, _ := m.skills.Get(sess.WorkspacePath, m.realHomeDir)
	wsKey := config.CanonicalSkillWorkspace(sess.WorkspacePath)

	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.skillSessions[sess.ID]
	if !ok || st.workspacePath != wsKey || st.compactionID != compactionID {
		sec, hasAny := buildSystemSkillsSectionFromEntries(entries)
		st = &sessionSkillState{
			workspacePath:      wsKey,
			compactionID:       compactionID,
			baselineSection:    sec,
			baselineHasSkills:  hasAny,
			lastNotifiedSkills: slices.Clone(entries),
			latestSkills:       slices.Clone(entries),
		}
		m.skillSessions[sess.ID] = st
	}
	return st.baselineSection, st.baselineHasSkills || len(entries) > 0
}

func (m *Manager) takePendingSkillDelta(sessionID, workspacePath string) string {
	wsKey := config.CanonicalSkillWorkspace(workspacePath)
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.skillSessions[sessionID]
	if !ok || st.workspacePath != wsKey || st.pendingDelta == "" {
		return ""
	}
	delta := st.pendingDelta
	st.pendingDelta = ""
	if st.latestSkills != nil {
		st.lastNotifiedSkills = slices.Clone(st.latestSkills)
	}
	return delta
}

// ReloadSkills rescans disk skills, queues Radix-KV-safe append-only <skills_reloaded>
// notices for tracked sessions sharing workspacePath, and publishes SSE skills.updated events.
// Safe to call from any goroutine (including tool-exec callbacks that already hold the
// workspace lock); the fan-out helpers acquire m.mu themselves.
func (m *Manager) ReloadSkills(sessionID, workspacePath string) config.SkillReloadSummary {
	ws := strings.TrimSpace(workspacePath)
	if ws == "" && sessionID != "" {
		if sess, err := m.store.GetSession(context.Background(), sessionID); err == nil {
			ws = sess.WorkspacePath
		}
	}
	summary := m.skills.Reload(ws, m.realHomeDir)
	m.applySkillReloadToSessions(ws, summary)
	m.publishSkillsUpdated(sessionID, ws, summary)
	return summary
}

// applySkillReloadToSessions fans a rescan summary out to tracked sessions
// sharing workspacePath. Callers must NOT hold m.mu: the function acquires it.
func (m *Manager) applySkillReloadToSessions(workspacePath string, summary config.SkillReloadSummary) {
	wsKey := config.CanonicalSkillWorkspace(workspacePath)
	m.mu.Lock()
	defer m.mu.Unlock()

	for id, st := range m.skillSessions {
		if st.workspacePath != wsKey {
			continue
		}
		added, updated, removed := config.DiffSkillHashes(st.lastNotifiedSkills, summary.Skills)
		st.latestSkills = slices.Clone(summary.Skills)
		if len(added)+len(updated)+len(removed) == 0 {
			st.pendingDelta = ""
			if run := m.activeRuns[id]; run != nil {
				run.clearSkillNotice()
			}
			continue
		}
		block := formatSkillsReloadedBlock(summary.Skills, added, updated, removed)
		if block == "" {
			continue
		}
		if run := m.activeRuns[id]; run != nil {
			run.setSkillNotice(block, summary.Skills)
			st.pendingDelta = ""
		} else {
			st.pendingDelta = block
		}
	}
}

func (m *Manager) ackSkillNoticeDelivered(sessionID string, run *activeRun, seq uint64, delivered []config.SkillEntry) {
	if seq == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	st, ok := m.skillSessions[sessionID]
	if !ok {
		run.consumeSkillNotice(seq)
		return
	}
	st.lastNotifiedSkills = slices.Clone(delivered)
	if run.consumeSkillNotice(seq) {
		return
	}
	added, updated, removed := config.DiffSkillHashes(st.lastNotifiedSkills, st.latestSkills)
	if len(added)+len(updated)+len(removed) > 0 {
		run.setSkillNotice(formatSkillsReloadedBlock(st.latestSkills, added, updated, removed), st.latestSkills)
	} else {
		run.clearSkillNotice()
	}
}

// promoteUnconsumedSkillDeltaLocked promotes any diff between lastNotifiedSkills
// and latestSkills to pendingDelta when an activeRun exits. Callers must hold m.mu.
func (m *Manager) promoteUnconsumedSkillDeltaLocked(sessionID string) {
	st, ok := m.skillSessions[sessionID]
	if !ok {
		return
	}
	added, updated, removed := config.DiffSkillHashes(st.lastNotifiedSkills, st.latestSkills)
	if len(added)+len(updated)+len(removed) > 0 {
		st.pendingDelta = formatSkillsReloadedBlock(st.latestSkills, added, updated, removed)
	} else {
		st.pendingDelta = ""
	}
}

// publishSkillsUpdated publishes a skills.updated SSE event to the calling
// session plus every tracked session sharing workspacePath. Callers must NOT hold
// m.mu: the function acquires it to snapshot the target set, then publishes outside it.
func (m *Manager) publishSkillsUpdated(sessionID, workspacePath string, summary config.SkillReloadSummary) {
	wsKey := config.CanonicalSkillWorkspace(workspacePath)
	targets := make(map[string]struct{})
	if sessionID != "" {
		targets[sessionID] = struct{}{}
	}
	m.mu.Lock()
	for id, st := range m.skillSessions {
		if st.workspacePath == wsKey {
			targets[id] = struct{}{}
		}
	}
	m.mu.Unlock()

	if len(targets) == 0 {
		return
	}
	payload, _ := json.Marshal(summary)
	now := m.nowFn().UTC()
	for id := range targets {
		m.hub.Publish(id, Event{
			Type:      "skills.updated",
			Payload:   payload,
			Timestamp: now,
		})
	}
}

func formatSkillsReloadedBlock(all []config.SkillEntry, added, updated, removed []string) string {
	if len(added)+len(updated)+len(removed) == 0 {
		return ""
	}
	byName := make(map[string]config.SkillEntry, len(all))
	for _, e := range all {
		byName[strings.ToLower(strings.TrimSpace(e.Name))] = e
	}

	var b strings.Builder
	b.WriteString("<skills_reloaded>\n")
	b.WriteString("Skills changed on disk mid-session. Use load_skill(name) to read newly added or updated instructions before relying on them.\n")
	writeReloadedSkillLines(&b, "Added", added, byName)
	writeReloadedSkillLines(&b, "Updated (re-call load_skill if previously loaded)", updated, byName)
	if len(removed) > 0 {
		b.WriteString("Removed: ")
		b.WriteString(strings.Join(removed, ", "))
		b.WriteByte('\n')
	}
	b.WriteString("</skills_reloaded>")
	return b.String()
}

func writeReloadedSkillLines(b *strings.Builder, label string, names []string, byName map[string]config.SkillEntry) {
	if len(names) == 0 {
		return
	}
	b.WriteString(label)
	b.WriteString(":\n")
	for _, name := range names {
		if entry, ok := byName[strings.ToLower(strings.TrimSpace(name))]; ok {
			b.WriteString(config.FormatSkillHeaderLine(entry))
			b.WriteByte('\n')
		} else {
			b.WriteString("- ")
			b.WriteString(name)
			b.WriteByte('\n')
		}
	}
}

func buildSystemSkillsSectionFromEntries(all []config.SkillEntry) (section string, hasAny bool) {
	if len(all) == 0 {
		return "", false
	}
	core, global := splitDiscoveredSkills(all)
	listed := make([]config.SkillEntry, 0, min(len(all), maxSystemPromptSkills))
	listed = append(listed, core...)
	truncatedGlobal := len(global) > maxInlineGlobalSkills
	if !truncatedGlobal {
		listed = append(listed, global...)
	}
	if len(listed) > maxSystemPromptSkills {
		listed = listed[:maxSystemPromptSkills]
	}

	var b strings.Builder
	b.WriteString("<available_skills>\n")
	b.WriteString("When a task matches a skill below, call load_skill(name) to read its full instructions before proceeding.\n")
	for _, entry := range listed {
		b.WriteString(config.FormatSkillHeaderLine(entry))
		b.WriteByte('\n')
	}
	if truncatedGlobal {
		b.WriteString("Additional global skills are shortlisted per turn when relevant; call load_skill(name) to read any listed skill.\n")
	}
	b.WriteString("</available_skills>")
	return b.String(), true
}

func selectTurnGlobalSkillsBlock(
	ctx context.Context,
	selector SkillSelector,
	catalogStore *config.SkillCatalog,
	workspacePath, homeDir, userPrompt string,
	explicitRefs []ContextRef,
) string {
	if selector == nil || strings.TrimSpace(userPrompt) == "" {
		return ""
	}
	var all []config.SkillEntry
	if catalogStore != nil {
		all, _ = catalogStore.Get(workspacePath, homeDir)
	} else {
		all = config.DiscoverSkills(workspacePath, homeDir)
	}
	_, global := splitDiscoveredSkills(all)
	if len(global) <= maxInlineGlobalSkills {
		return ""
	}

	catalog, byNorm := buildGlobalSkillCatalog(global, explicitRefs)
	if len(catalog) == 0 {
		return ""
	}

	pickedNames := queryShortlistedGlobalSkills(ctx, selector, userPrompt, catalog)
	if len(pickedNames) == 0 {
		return ""
	}

	var b strings.Builder
	b.WriteString("<suggested_global_skills>\n")
	b.WriteString("Relevant global skills matched for this request (call load_skill(name) to read full instructions if helpful):\n")
	seen := make(map[string]bool, len(pickedNames))
	added := 0
	for _, rawName := range pickedNames {
		norm := strings.ToLower(strings.TrimSpace(rawName))
		entry, ok := byNorm[norm]
		if !ok || seen[norm] {
			continue
		}
		seen[norm] = true
		b.WriteString(config.FormatSkillHeaderLine(entry))
		b.WriteByte('\n')
		added++
		if added >= maxSidecarSelectedSkills {
			break
		}
	}
	if added == 0 {
		return ""
	}
	b.WriteString("</suggested_global_skills>")
	return b.String()
}

func buildGlobalSkillCatalog(global []config.SkillEntry, explicitRefs []ContextRef) ([]engine.SkillDescriptor, map[string]config.SkillEntry) {
	explicit := make(map[string]bool)
	for _, ref := range explicitRefs {
		if strings.EqualFold(ref.Kind, "skill") {
			explicit[strings.ToLower(strings.TrimSpace(ref.SkillName))] = true
		}
	}
	catalog := make([]engine.SkillDescriptor, 0, len(global))
	byNorm := make(map[string]config.SkillEntry, len(global))
	for _, entry := range global {
		norm := strings.ToLower(strings.TrimSpace(entry.Name))
		if norm == "" || explicit[norm] {
			continue
		}
		byNorm[norm] = entry
		catalog = append(catalog, engine.SkillDescriptor{
			Name:         entry.Name,
			Description:  entry.Description,
			Path:         entry.Path,
			ExistsOnDisk: true,
		})
	}
	return catalog, byNorm
}

func queryShortlistedGlobalSkills(ctx context.Context, selector SkillSelector, userPrompt string, catalog []engine.SkillDescriptor) []string {
	var picked []string
	for start := 0; start < len(catalog) && len(picked) < maxSidecarSelectedSkills; start += maxShortlistCatalog {
		end := min(start+maxShortlistCatalog, len(catalog))
		resp, err := selector.SelectSkills(ctx, engine.SkillSelectRequest{
			UserTurn:    userPrompt,
			Catalog:     catalog[start:end],
			MaxSelected: maxSidecarSelectedSkills,
		})
		if err != nil {
			continue
		}
		if len(resp.Selected) > 0 {
			picked = append(picked, resp.Selected...)
			continue
		}
		if resp.NeedsSkill && len(resp.Shortlisted) > 0 {
			limit := min(3, len(resp.Shortlisted))
			picked = append(picked, resp.Shortlisted[:limit]...)
		}
	}
	return picked
}
