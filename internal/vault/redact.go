package vault

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

const (
	// MinRedactSecretBytes avoids false-positive corruption on short trivial tokens.
	MinRedactSecretBytes = 6
	// MinDerivedEncodingBytes skips derived encodings for short secrets.
	MinDerivedEncodingBytes = 8
	maxVariantBytes         = 16 * 1024
	maxEscapeSeqLen         = 256
	maxShadowLineBytes      = 4096
	redactedToken           = "[REDACTED]"
	//nolint:gosec // G101: static redaction marker, not a credential.
	redactedLineToken = "[REDACTED LINE]"
)

// SessionRedactor performs per-session/run isolated, pre-injection, longest-first
// Aho-Corasick multi-encoding redaction plus line-level ANSI/CSI/zero-width scrubbing.
type SessionRedactor struct {
	mu      sync.RWMutex
	matcher *acMatcher
	seen    map[string]struct{}
	rawList [][]byte
}

// NewSessionRedactor creates an isolated empty SessionRedactor.
func NewSessionRedactor() *SessionRedactor {
	return &SessionRedactor{
		seen: make(map[string]struct{}),
	}
}

// RegisterSecret registers a decrypted secret value (and derived encodings) before execution.
func (r *SessionRedactor) RegisterSecret(secret []byte) {
	if r == nil || len(secret) < MinRedactSecretBytes {
		return
	}
	variants := buildRedactionVariants(secret)
	if len(variants) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	added := false
	for _, v := range variants {
		if len(v) < MinRedactSecretBytes || len(v) > maxVariantBytes {
			continue
		}
		key := string(v)
		if _, ok := r.seen[key]; ok {
			continue
		}
		r.seen[key] = struct{}{}
		cp := make([]byte, len(v))
		copy(cp, v)
		r.rawList = append(r.rawList, cp)
		added = true
	}
	if added {
		r.matcher = newACMatcher(r.rawList)
	}
}

// Clear wipes all registered secret variants from memory.
func (r *SessionRedactor) Clear() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, b := range r.rawList {
		clear(b)
	}
	r.rawList = nil
	r.seen = make(map[string]struct{})
	r.matcher = nil
}

func (r *SessionRedactor) snapshot() *acMatcher {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.matcher
}

// RedactBytes scrubs direct multi-encoding matches and ANSI/ZW split-token lines.
func (r *SessionRedactor) RedactBytes(in []byte) []byte {
	m := r.snapshot()
	if m == nil || len(in) == 0 {
		return in
	}
	sw := r.NewStreamWriter()
	var out []byte
	out = append(out, sw.Write(in)...)
	out = append(out, sw.Flush()...)
	return out
}

// RedactString scrubs s and returns the redacted string.
func (r *SessionRedactor) RedactString(s string) string {
	m := r.snapshot()
	if m == nil || len(s) == 0 {
		return s
	}
	return string(r.RedactBytes([]byte(s)))
}

// StreamWriter performs stateful per-stream overlap redaction with line-level ANSI/ZW stripping.
// Call Flush() after the stream completes to release buffered trailing bytes safely.
type StreamWriter struct {
	redactor *SessionRedactor
	carry    []byte
}

// NewStreamWriter creates an independent stateful redactor for one stream (stdout or stderr).
func (r *SessionRedactor) NewStreamWriter() *StreamWriter {
	return &StreamWriter{redactor: r}
}

// Write processes chunk, returning bytes that are safe to emit immediately.
func (sw *StreamWriter) Write(chunk []byte) []byte {
	m := sw.redactor.snapshot()
	if m == nil || len(chunk) == 0 {
		return chunk
	}
	buf := make([]byte, 0, len(sw.carry)+len(chunk))
	buf = append(buf, sw.carry...)
	buf = append(buf, chunk...)
	sw.carry = nil

	// Process complete newline-delimited lines immediately so ANSI/ZW line checks work cleanly.
	var out []byte
	for {
		idx := bytes.IndexByte(buf, '\n')
		if idx < 0 {
			break
		}
		line := buf[:idx]
		out = append(out, redactOneLine(m, line)...)
		out = append(out, '\n')
		buf = buf[idx+1:]
	}

	// Keep bounded overlap for lines without newlines.
	keep := min(max(m.maxLen-1, 0), maxShadowLineBytes)
	if len(buf) > keep && len(buf) > maxShadowLineBytes {
		// Flush prefix while holding trailing overlap bytes.
		flushEnd := len(buf) - keep
		seg := redactOneLine(m, buf[:flushEnd])
		out = append(out, seg...)
		sw.carry = append(sw.carry[:0], buf[flushEnd:]...)
	} else {
		sw.carry = append(sw.carry[:0], buf...)
	}
	return out
}

// Flush emits and redacts any remaining buffered trailing bytes.
func (sw *StreamWriter) Flush() []byte {
	if len(sw.carry) == 0 {
		return nil
	}
	rem := sw.carry
	sw.carry = nil
	m := sw.redactor.snapshot()
	if m == nil {
		return rem
	}
	return redactOneLine(m, rem)
}

func redactOneLine(m *acMatcher, line []byte) []byte {
	if len(line) == 0 {
		return line
	}
	candidate := line
	// First pass: direct Aho-Corasick match replacement on raw bytes.
	if m.hasMatch(line) {
		candidate = m.replaceAll(line, []byte(redactedToken))
	}
	// Always run secondary ANSI/ZW check on the resulting line so a raw match
	// on the same line can never mask a second ANSI/zero-width-split secret.
	stripped := stripInvisibleAndANSI(candidate)
	if len(stripped) != len(candidate) && m.hasMatch(stripped) {
		return []byte(redactedLineToken)
	}
	return candidate
}

func buildRedactionVariants(secret []byte) [][]byte {
	out := make([][]byte, 0, 12)
	trimmed := bytes.TrimRight(secret, "\r\n")
	out = append(out, secret)
	if len(trimmed) >= MinRedactSecretBytes && !bytes.Equal(trimmed, secret) {
		out = append(out, trimmed)
	}
	if len(secret) < MinDerivedEncodingBytes {
		return out
	}
	baseStr := string(trimmed)
	withNL := append(append([]byte(nil), trimmed...), '\n')
	out = append(out,
		[]byte(base64.StdEncoding.EncodeToString(trimmed)),
		[]byte(base64.StdEncoding.EncodeToString(withNL)),
		[]byte(base64.RawStdEncoding.EncodeToString(trimmed)),
		[]byte(base64.URLEncoding.EncodeToString(trimmed)),
		[]byte(base64.RawURLEncoding.EncodeToString(trimmed)),
		[]byte(hex.EncodeToString(trimmed)),
		[]byte(strings.ToUpper(hex.EncodeToString(trimmed))),
		[]byte(url.QueryEscape(baseStr)),
		[]byte(url.PathEscape(baseStr)),
	)
	if j, err := json.Marshal(baseStr); err == nil && len(j) >= 2 {
		out = append(out, j[1:len(j)-1])
	}
	return out
}

// stripInvisibleAndANSI runs a bounded-state byte stripper removing ANSI CSI/OSC/DCS/APC/PM/SOS,
// 2-byte ESC, 8-bit C1 controls (0x80-0x9F), unicode.Cf (bidi, zero-width, Tags), and variation selectors.
func stripInvisibleAndANSI(src []byte) []byte {
	out := make([]byte, 0, len(src))
	for i := 0; i < len(src); {
		if src[i] == 0x1b && i+1 < len(src) {
			if skip := measureEscapeSeq(src[i:]); skip > 0 {
				i += skip
				continue
			}
		}
		if src[i] < utf8.RuneSelf {
			if !isASCIIControlStealth(src[i]) {
				out = append(out, src[i])
			}
			i++
			continue
		}
		r, size := utf8.DecodeRune(src[i:])
		if !shouldDropRune(src[i], r, size) {
			out = append(out, src[i:i+size]...)
		}
		i += size
	}
	return out
}

func isASCIIControlStealth(b byte) bool {
	return (b < 0x20 && b != '\t' && b != '\n') || b == 0x7f
}

func shouldDropRune(first byte, r rune, size int) bool {
	if r == utf8.RuneError && size == 1 {
		return first >= 0x80 && first <= 0x9f
	}
	return isStealthRune(r)
}

func measureEscapeSeq(s []byte) int {
	if len(s) < 2 || s[0] != 0x1b {
		return 0
	}
	limit := min(len(s), maxEscapeSeqLen)
	switch s[1] {
	case '[':
		return scanCSILen(s, limit)
	case ']', 'P', '_', '^', 'X':
		return scanStringSeqLen(s, limit)
	case '(', ')', '*', '+':
		if len(s) >= 3 {
			return 3
		}
		return 2
	default:
		return 2
	}
}

func scanCSILen(s []byte, limit int) int {
	for j := 2; j < limit; j++ {
		if s[j] >= 0x40 && s[j] <= 0x7e {
			return j + 1
		}
	}
	return limit
}

func scanStringSeqLen(s []byte, limit int) int {
	for j := 2; j < limit; j++ {
		if s[j] == 0x07 {
			return j + 1
		}
		if s[j] == 0x1b && j+1 < limit && s[j+1] == '\\' {
			return j + 2
		}
	}
	return limit
}

func isStealthRune(r rune) bool {
	if r >= 0x80 && r <= 0x9f {
		return true
	}
	if unicode.Is(unicode.Cf, r) {
		return true
	}
	switch r {
	case 0x00AD, 0x034F, 0x180E:
		return true
	}
	return (r >= 0xFE00 && r <= 0xFE0F) || (r >= 0xE0000 && r <= 0xE007F)
}

type approvalSanitizer struct {
	sb        strings.Builder
	newlines  int
	wsWidth   int
	combining int
}

func (a *approvalSanitizer) flushWS() {
	if a.wsWidth >= 16 {
		fmt.Fprintf(&a.sb, "⟨+%d spaces⟩", a.wsWidth)
	} else {
		for range a.wsWidth {
			a.sb.WriteByte(' ')
		}
	}
	a.wsWidth = 0
}

func (a *approvalSanitizer) flushNL() {
	if a.newlines >= 3 {
		fmt.Fprintf(&a.sb, "\n⟨+%d newlines⟩\n", a.newlines)
	} else {
		for range a.newlines {
			a.sb.WriteByte('\n')
		}
	}
	a.newlines = 0
}

func (a *approvalSanitizer) flushCombining() {
	if a.combining > 2 {
		fmt.Fprintf(&a.sb, "⟨+%d combining⟩", a.combining-2)
	}
	a.combining = 0
}

func (a *approvalSanitizer) writeRune(r rune) {
	if r == '\n' {
		a.flushWS()
		a.flushCombining()
		a.newlines++
		return
	}
	if a.newlines > 0 {
		a.flushNL()
	}
	if r == ' ' || r == '\t' || isAnomalousSpace(r) {
		a.flushCombining()
		if r == '\t' {
			a.wsWidth += 8
		} else {
			a.wsWidth++
		}
		return
	}
	if a.wsWidth > 0 {
		a.flushWS()
	}
	if isStealthRune(r) || r < 0x20 || r == 0x7f {
		a.flushCombining()
		fmt.Fprintf(&a.sb, "⟨U+%04X⟩", r)
		return
	}
	if unicode.In(r, unicode.Mn, unicode.Me, unicode.Mc) {
		a.combining++
		if a.combining <= 2 {
			a.sb.WriteRune(r)
		}
		return
	}
	a.flushCombining()
	a.sb.WriteRune(r)
}

// SanitizeApprovalDisplay neutralizes invisible controls, bidi overrides, Unicode Tags,
// combining-mark floods, excessive blank lines, and wide horizontal whitespace runs on
// the DISPLAY COPY of an approval or secret-request card (never mutating executed bytes).
func SanitizeApprovalDisplay(s string) string {
	if s == "" {
		return ""
	}
	var a approvalSanitizer
	a.sb.Grow(len(s))
	for _, r := range s {
		a.writeRune(r)
	}
	a.flushWS()
	a.flushNL()
	a.flushCombining()
	return a.sb.String()
}

func isAnomalousSpace(r rune) bool {
	if r != ' ' && r != '\t' && r != '\n' && unicode.IsSpace(r) {
		return true
	}
	switch r {
	case 0x2800, 0x115F, 0x1160, 0x3164, 0xFFA0:
		return true
	default:
		return false
	}
}
