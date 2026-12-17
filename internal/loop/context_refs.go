package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

const (
	maxContextRefsPerTurn  = 12
	maxContextFileBytes    = 24 * 1024
	maxContextSkillBytes   = 24 * 1024
	maxContextChatBytes    = 8 * 1024
	maxContextChatMessages = 6
)

// ContextRef represents one explicit /skill, /mcp, @file, or @chat chip attached to a user turn.
type ContextRef struct {
	Kind       string `json:"kind"` // "file" | "chat" | "skill" | "mcp"
	Label      string `json:"label"`
	Path       string `json:"path,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	SkillName  string `json:"skill_name,omitempty"`
	ServerName string `json:"server_name,omitempty"`
	ToolName   string `json:"tool_name,omitempty"`
}

type userPartPayload struct {
	ContextRefs     []ContextRef `json:"context_refs,omitempty"`
	InjectedContext string       `json:"injected_context,omitempty"`
}

func (m *Manager) resolveUserContextRefs(ctx context.Context, sess store.Session, refs []ContextRef) (string, bool) {
	if len(refs) == 0 {
		return "", false
	}
	if len(refs) > maxContextRefsPerTurn {
		refs = refs[:maxContextRefsPerTurn]
	}

	var (
		blocks  []string
		usesMCP bool
	)
	for _, ref := range refs {
		switch strings.ToLower(strings.TrimSpace(ref.Kind)) {
		case "file":
			if block := readWorkspaceContextFile(sess.WorkspacePath, ref.Path); block != "" {
				blocks = append(blocks, block)
			}
		case "chat":
			if block := m.readConversationContext(ctx, ref.SessionID); block != "" {
				blocks = append(blocks, block)
			}
		case "skill":
			if block := m.readSkillContext(sess.WorkspacePath, ref.SkillName); block != "" {
				blocks = append(blocks, block)
			}
		case "mcp":
			usesMCP = true
			if srv := strings.TrimSpace(ref.ServerName); srv != "" {
				tool := strings.TrimSpace(ref.ToolName)
				blocks = append(blocks, fmt.Sprintf(
					"<requested_mcp_tool server=%q tool=%q>\nInvoke via call_mcp_tool(server_name=%q, tool_name=%q, arguments={...}) if helpful for this request.\n</requested_mcp_tool>",
					srv, tool, srv, tool,
				))
			}
		}
	}
	return strings.Join(blocks, "\n\n"), usesMCP
}

func readWorkspaceContextFile(workspacePath, relPath string) string {
	ws := strings.TrimSpace(workspacePath)
	rel := strings.TrimPrefix(strings.TrimSpace(relPath), "/")
	if ws == "" || rel == "" || strings.Contains(rel, "..") {
		return ""
	}
	root, err := os.OpenRoot(ws)
	if err != nil {
		return ""
	}
	defer func() { _ = root.Close() }()

	f, err := root.Open(rel)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()

	raw, err := io.ReadAll(io.LimitReader(f, maxContextFileBytes+1))
	if err != nil || len(raw) == 0 {
		return ""
	}
	truncated := len(raw) > maxContextFileBytes
	if truncated {
		raw = raw[:maxContextFileBytes]
	}
	if strings.IndexByte(string(raw), 0) >= 0 {
		return ""
	}
	suffix := ""
	if truncated {
		suffix = "\n... (truncated to 24 KiB)"
	}
	return fmt.Sprintf("<context_file path=%q>\n%s%s\n</context_file>", rel, string(raw), suffix)
}

func collectMessageExcerpts(msgs []store.Message, partsByMsg map[string][]store.MessagePart) []string {
	var excerpts []string
	for i := len(msgs) - 1; i >= 0 && len(excerpts) < maxContextChatMessages; i-- {
		msg := msgs[i]
		if msg.CompactionState != store.CompactionActive || (msg.Role != store.RoleUser && msg.Role != store.RoleAssistant) {
			continue
		}
		txt := strings.TrimSpace(joinTextParts(partsByMsg[msg.ID]))
		if txt == "" {
			continue
		}
		if len(txt) > 1200 {
			txt = txt[:1200] + "…"
		}
		excerpts = append(excerpts, fmt.Sprintf("[%s]: %s", msg.Role, txt))
	}
	return excerpts
}

func (m *Manager) readConversationContext(ctx context.Context, sessionID string) string {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return ""
	}
	other, err := m.store.GetSession(ctx, sid)
	if err != nil {
		return ""
	}
	msgs, partsByMsg, err := m.store.ListMessages(ctx, sid)
	if err != nil {
		return ""
	}
	excerpts := collectMessageExcerpts(msgs, partsByMsg)
	if len(excerpts) == 0 {
		return ""
	}
	for i, j := 0, len(excerpts)-1; i < j; i, j = i+1, j-1 {
		excerpts[i], excerpts[j] = excerpts[j], excerpts[i]
	}
	joined := strings.Join(excerpts, "\n")
	if len(joined) > maxContextChatBytes {
		joined = joined[:maxContextChatBytes] + "…"
	}
	return fmt.Sprintf("<context_conversation id=%q title=%q>\n%s\n</context_conversation>", other.ID, other.Title, joined)
}

func (m *Manager) readSkillContext(workspacePath, skillName string) string {
	entry, body, err := config.ReadSkillBody(workspacePath, m.realHomeDir, skillName)
	if err != nil || strings.TrimSpace(body) == "" {
		return ""
	}
	if len(body) > maxContextSkillBytes {
		body = body[:maxContextSkillBytes] + "\n... (truncated)"
	}
	return fmt.Sprintf("<skill_instructions name=%q source=%q>\n%s\n</skill_instructions>", entry.Name, entry.Source, body)
}

func encodeUserPartPayload(refs []ContextRef, injected string) *string {
	if len(refs) == 0 && strings.TrimSpace(injected) == "" {
		return nil
	}
	raw, err := json.Marshal(userPartPayload{
		ContextRefs:     refs,
		InjectedContext: injected,
	})
	if err != nil {
		return nil
	}
	s := string(raw)
	return &s
}

func extractInjectedContext(parts []store.MessagePart) (injected string, usesMCP bool) {
	for _, p := range parts {
		if p.Kind != store.PartText || p.PayloadJSON == nil {
			continue
		}
		var payload userPartPayload
		if err := json.Unmarshal([]byte(*p.PayloadJSON), &payload); err != nil {
			continue
		}
		if payload.InjectedContext != "" {
			injected = payload.InjectedContext
		}
		for _, r := range payload.ContextRefs {
			if strings.EqualFold(r.Kind, "mcp") {
				usesMCP = true
			}
		}
	}
	return injected, usesMCP
}
