package loop

import (
	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

type sessionInstructionState struct {
	workspacePath   string
	compactionID    string
	baselineSection string
}

// resolveSessionInstructionsBaseline latches common and Qwegn-specific AGENTS.md instructions
// per (session, workspace, compaction) so mid-session edits never invalidate Radix KV prefixes.
func (m *Manager) resolveSessionInstructionsBaseline(sess store.Session, compactionID string) string {
	wsKey := config.CanonicalSkillWorkspace(sess.WorkspacePath)

	m.mu.Lock()
	if st, ok := m.instructionSessions[sess.ID]; ok && st.workspacePath == wsKey && st.compactionID == compactionID {
		sec := st.baselineSection
		m.mu.Unlock()
		return sec
	}
	m.mu.Unlock()

	entries := config.DiscoverInstructions(sess.WorkspacePath, m.agentDataDir, m.realHomeDir)
	section := config.FormatInstructionsSection(entries)

	m.mu.Lock()
	if st, ok := m.instructionSessions[sess.ID]; ok && st.workspacePath == wsKey && st.compactionID == compactionID {
		sec := st.baselineSection
		m.mu.Unlock()
		return sec
	}
	m.instructionSessions[sess.ID] = &sessionInstructionState{
		workspacePath:   wsKey,
		compactionID:    compactionID,
		baselineSection: section,
	}
	m.mu.Unlock()
	return section
}
