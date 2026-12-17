package loop

import (
	"context"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/qwegnai/qwegn-agent/internal/store"
)

const maxAutoCaptionRunes = 56

type sessionTitleUpdater interface {
	UpdateSession(ctx context.Context, id string, patch store.SessionPatch) (store.Session, error)
}

var (
	orderedListPrefixRe = regexp.MustCompile(`^\d{1,3}[.)]\s+`)
	slashPrefixRe       = regexp.MustCompile(`^/(plan|goal|orchestrate|delegate|autopilot|web)(?:\s+|$)`)
	slashSkillToolRe    = regexp.MustCompile(`^/(skill|mcp):([^\s]+)(?:\s+([\s\S]*))?$`)
)

// IsDefaultSessionTitle reports whether title is empty or a placeholder created for new sessions.
func IsDefaultSessionTitle(title string) bool {
	switch strings.ToLower(strings.TrimSpace(title)) {
	case "", "new agent session", "new session", "untitled", "untitled session", "new chat", "new conversation":
		return true
	default:
		return false
	}
}

// DeriveSessionTitle derives a concise, human-readable caption from the first user prompt.
func DeriveSessionTitle(content string, refs []ContextRef, attachments []AttachmentInput) string {
	if raw, fromCode := extractMeaningfulPromptText(content); raw != "" {
		if title := finalizeCaption(raw, !fromCode); title != "" {
			return title
		}
	}
	if fallback := fallbackCaptionFromContext(refs, attachments); fallback != "" {
		return truncateCaptionRunes(fallback, maxAutoCaptionRunes)
	}
	return ""
}

func (m *Manager) maybeAutoCaptionSession(ctx context.Context, sess store.Session, userMsgSeq int, req TurnRequest) string {
	if userMsgSeq != 1 || !IsDefaultSessionTitle(sess.Title) {
		return ""
	}
	caption := DeriveSessionTitle(req.Content, req.ContextRefs, req.Attachments)
	if caption == "" {
		return ""
	}
	updater, ok := m.store.(sessionTitleUpdater)
	if !ok {
		return ""
	}
	updated, err := updater.UpdateSession(ctx, sess.ID, store.SessionPatch{Title: &caption})
	if err != nil {
		if m.logger != nil {
			m.logger.Warn("auto-caption update failed", "session_id", sess.ID, "err", err)
		}
		return ""
	}
	return updated.Title
}

func extractMeaningfulPromptText(content string) (string, bool) {
	trimmedContent := strings.TrimSpace(content)
	if trimmedContent != "" {
		stripped := stripLeadingSlashPrefix(trimmedContent)
		if stripped != "" && stripped != trimmedContent {
			trimmedContent = stripped
		}
	}
	lines := strings.Split(strings.ReplaceAll(trimmedContent, "\r\n", "\n"), "\n")
	proseLines, codeLines, firstFenceLang := collectPromptCandidateLines(lines)
	if len(proseLines) > 0 {
		return proseLines[0], false
	}
	if len(codeLines) > 0 {
		return codeLines[0], true
	}
	if firstFenceLang != "" {
		return "Code snippet (" + firstFenceLang + ")", false
	}
	if strings.Contains(content, "```") {
		return "Code snippet", false
	}
	return "", false
}

func collectPromptCandidateLines(lines []string) (proseLines, codeLines []string, firstFenceLang string) {
	inFence := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(trimmed, "```"); ok {
			if !inFence && firstFenceLang == "" {
				firstFenceLang = strings.TrimSpace(rest)
			}
			inFence = !inFence
			continue
		}
		if inFence {
			if trimmed != "" {
				codeLines = append(codeLines, trimmed)
			}
			continue
		}
		if clean := cleanPromptLine(trimmed); clean != "" {
			proseLines = append(proseLines, clean)
		}
	}
	return proseLines, codeLines, firstFenceLang
}

func cleanPromptLine(line string) string {
	if line == "" || isHorizontalRule(line) {
		return ""
	}
	for {
		prev := line
		line = strings.TrimLeft(line, "#> \t")
		for _, prefix := range []string{"- [ ] ", "- [x] ", "- [X] ", "- ", "* ", "+ "} {
			if rest, ok := strings.CutPrefix(line, prefix); ok {
				line = strings.TrimSpace(rest)
				break
			}
		}
		line = orderedListPrefixRe.ReplaceAllString(line, "")
		line = stripLeadingSlashPrefix(line)
		line = strings.TrimSpace(line)
		if line == prev {
			break
		}
	}
	if line == "" || isHorizontalRule(line) {
		return ""
	}
	return line
}

func stripLeadingSlashPrefix(line string) string {
	lower := strings.ToLower(line)
	if loc := slashPrefixRe.FindStringIndex(lower); loc != nil {
		rest := strings.TrimSpace(line[loc[1]:])
		if rest != "" {
			return rest
		}
		// Keep bare command word without leading slash if user sent only "/plan".
		return strings.TrimPrefix(line, "/")
	}
	if m := slashSkillToolRe.FindStringSubmatch(line); m != nil {
		if rest := strings.TrimSpace(m[3]); rest != "" {
			return rest
		}
		return m[2]
	}
	return line
}

func isHorizontalRule(s string) bool {
	if len(s) < 3 {
		return false
	}
	for _, r := range s {
		if r != '-' && r != '*' && r != '_' && !unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

func finalizeCaption(raw string, capitalize bool) string {
	collapsed := strings.Join(strings.Fields(raw), " ")
	if collapsed == "" {
		return ""
	}
	if capitalize {
		if cut := sentenceBoundaryCut(collapsed); cut != "" {
			collapsed = cut
		}
	}
	collapsed = trimTrailingWeakPunct(collapsed)
	if collapsed == "" {
		return ""
	}
	collapsed = truncateCaptionRunes(collapsed, maxAutoCaptionRunes)
	if capitalize {
		return capitalizeLeadingWord(collapsed)
	}
	return collapsed
}

func sentenceBoundaryCut(s string) string {
	runes := []rune(s)
	limit := min(len(runes), maxAutoCaptionRunes+1)
	for i := 14; i+1 < limit; i++ {
		if (runes[i] == '.' || runes[i] == '?' || runes[i] == '!') && unicode.IsSpace(runes[i+1]) {
			if runes[i] == '.' {
				return strings.TrimSpace(string(runes[:i]))
			}
			return strings.TrimSpace(string(runes[:i+1]))
		}
	}
	return ""
}

func trimTrailingWeakPunct(s string) string {
	return strings.TrimSpace(strings.TrimRight(s, ":;,-–—."))
}

func truncateCaptionRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	if maxRunes <= 1 {
		return "…"
	}
	budget := maxRunes - 1
	cut := budget
	for i := budget; i > budget/2; i-- {
		if unicode.IsSpace(runes[i]) {
			cut = i
			break
		}
	}
	trimmed := strings.TrimRightFunc(string(runes[:cut]), unicode.IsSpace)
	trimmed = trimTrailingWeakPunct(trimmed)
	if trimmed == "" {
		trimmed = string(runes[:budget])
	}
	return trimmed + "…"
}

func capitalizeLeadingWord(s string) string {
	first, size := utf8.DecodeRuneInString(s)
	if first == utf8.RuneError || !unicode.IsLower(first) {
		return s
	}
	token := s
	if idx := strings.IndexFunc(s, unicode.IsSpace); idx >= 0 {
		token = s[:idx]
	}
	if looksLikeIdentifierOrPath(token) {
		return s
	}
	return string(unicode.ToUpper(first)) + s[size:]
}

func looksLikeIdentifierOrPath(tok string) bool {
	if strings.ContainsAny(tok, "/\\._:-`") {
		return true
	}
	for i, r := range tok {
		if i > 0 && unicode.IsUpper(r) {
			return true
		}
	}
	return false
}

func fallbackCaptionFromContext(refs []ContextRef, attachments []AttachmentInput) string {
	for _, ref := range refs {
		if label := strings.TrimSpace(ref.Label); label != "" {
			return label
		}
		if ref.Path != "" {
			return filepath.Base(ref.Path)
		}
		if ref.SkillName != "" {
			return ref.SkillName
		}
		if ref.ServerName != "" && ref.ToolName != "" {
			return ref.ServerName + "/" + ref.ToolName
		}
	}
	for _, att := range attachments {
		if name := strings.TrimSpace(att.Name); name != "" {
			return name
		}
		mime := strings.ToLower(strings.TrimSpace(att.MIME))
		switch {
		case strings.HasPrefix(mime, "video/"):
			return "Video attachment"
		case strings.HasPrefix(mime, "image/"):
			return "Image attachment"
		default:
			return "Media attachment"
		}
	}
	return ""
}
