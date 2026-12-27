package loop

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	reasoningLoopWarmupBytes   = 3072
	reasoningLoopCheckStride   = 256
	contentLoopWarmupBytes     = 4096
	contentLoopCheckStride     = 512
	loopEvalTailBytes          = 10240
	longReasoningEvalTailBytes = 14336
	longReasoningTriggerBytes  = 16384
	reasoningClauseWindow      = 64
	contentClauseWindow        = 80
	reasoningMinWindowChars    = 1400
	contentMinWindowChars      = 2500
	reasoningMaxNoveltyRatio   = 0.38
	longReasoningMaxTrigram    = 0.36
	contentMaxStemNovelty      = 0.22
	contentMaxTrigramNovelty   = 0.25
	maxSanitizedReasoningBytes = 1024
	sanitizedReasoningSuffix   = "\n[Repetitive reasoning truncated]"
)

type streamLoopAbortError struct {
	channel string
	reason  string
	chars   int
}

func (e *streamLoopAbortError) Error() string {
	return fmt.Sprintf("loop: aborted repetitive %s stream (%s) after %d bytes", e.channel, e.reason, e.chars)
}

type streamLoopDetector struct {
	isReasoning   bool
	buf           strings.Builder
	lastCheckSize int
}

func newStreamLoopDetector(isReasoning bool) *streamLoopDetector {
	return &streamLoopDetector{isReasoning: isReasoning}
}

// Write appends delta and reports whether sustained degenerate repetition has been detected.
func (d *streamLoopDetector) Write(delta string) (tripped bool, reason string) {
	if delta == "" {
		return false, ""
	}
	d.buf.WriteString(delta)
	n := d.buf.Len()
	warmup := contentLoopWarmupBytes
	stride := contentLoopCheckStride
	if d.isReasoning {
		warmup = reasoningLoopWarmupBytes
		stride = reasoningLoopCheckStride
	}
	if n < warmup || n-d.lastCheckSize < stride {
		return false, ""
	}
	d.lastCheckSize = n
	return detectLoopInText(d.buf.String(), d.isReasoning)
}

// isDegenerateReasoning deterministically detects whether a persisted reasoning block
// contains sustained repetitive looping so history replay and compaction can sanitize it
// without breaking Radix KV cache stability for clean turns.
func isDegenerateReasoning(text string) bool {
	if len(text) < reasoningLoopWarmupBytes {
		return false
	}
	if tripped, _ := detectLoopInText(text, true); tripped {
		return true
	}
	if len(text) <= loopEvalTailBytes {
		return false
	}
	// Check the midpoint slice as well in case a brief final line broke the exact tail.
	midEnd := len(text) * 3 / 4
	midStart := max(0, midEnd-loopEvalTailBytes)
	midStart = alignUTF8Start(text, midStart)
	midEnd = alignUTF8Start(text, midEnd)
	if midEnd > midStart {
		if tripped, _ := detectLoopInText(text[midStart:midEnd], true); tripped {
			return true
		}
	}
	return false
}

// sanitizeLoopingReasoning preserves a compact, UTF-8-safe, non-empty leading prefix of a
// looping reasoning block followed by a fixed marker. Keeping non-empty reasoning_content
// preserves Qwen3.8/Qwen4 <think>...</think> template boundaries.
func sanitizeLoopingReasoning(text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return strings.TrimSpace(sanitizedReasoningSuffix)
	}
	if len(trimmed) <= maxSanitizedReasoningBytes {
		return trimmed + sanitizedReasoningSuffix
	}
	cut := truncateUTF8Bytes(trimmed, maxSanitizedReasoningBytes)
	if idx := strings.LastIndex(cut, "\n"); idx >= maxSanitizedReasoningBytes/2 {
		cut = cut[:idx]
	} else if idx := strings.LastIndex(cut, ". "); idx >= maxSanitizedReasoningBytes/2 {
		cut = cut[:idx+1]
	}
	cut = strings.TrimSpace(cut)
	if cut == "" {
		return strings.TrimSpace(sanitizedReasoningSuffix)
	}
	return cut + sanitizedReasoningSuffix
}

func detectLoopInText(full string, isReasoning bool) (bool, string) {
	tail := tailSliceUTF8(full, loopEvalTailBytes)
	minBlock := 64
	minRepeats := 5
	if isReasoning {
		minBlock = 40
		minRepeats = 4
	}
	if detectPeriodicTail(tail, minBlock, minRepeats) {
		return true, "exact periodic tail repetition"
	}
	if ok, reason := detectClauseNoveltyCollapse(tail, isReasoning); ok {
		return true, reason
	}
	if isReasoning && len(full) >= longReasoningTriggerBytes {
		longTail := tailSliceUTF8(full, longReasoningEvalTailBytes)
		if words := normalizedWords(longTail); len(words) >= 600 {
			if ratio := wordTrigramUniqueness(words); ratio <= longReasoningMaxTrigram {
				return true, fmt.Sprintf("sustained long-reasoning 3-gram collapse (%.2f)", ratio)
			}
		}
	}
	return false, ""
}

func detectClauseNoveltyCollapse(tail string, isReasoning bool) (bool, string) {
	clauses := extractNormalizedClauses(tail)
	winSize := contentClauseWindow
	minChars := contentMinWindowChars
	if isReasoning {
		winSize = reasoningClauseWindow
		minChars = reasoningMinWindowChars
	}
	if len(clauses) < winSize {
		return false, ""
	}
	win := clauses[len(clauses)-winSize:]
	winChars := 0
	for _, c := range win {
		winChars += len(c)
	}
	if winChars < minChars {
		return false, ""
	}
	stemRatio := clauseStemUniqueness(win)
	triRatio := windowWordTrigramUniqueness(win)
	if isReasoning {
		score := min(stemRatio, triRatio)
		if score <= reasoningMaxNoveltyRatio {
			return true, fmt.Sprintf("paraphrase clause loop (stem=%.2f, trigram=%.2f)", stemRatio, triRatio)
		}
		return false, ""
	}
	if stemRatio <= contentMaxStemNovelty && triRatio <= contentMaxTrigramNovelty {
		return true, fmt.Sprintf("repetitive content loop (stem=%.2f, trigram=%.2f)", stemRatio, triRatio)
	}
	return false, ""
}

func detectPeriodicTail(tail string, minPeriod, minRepeats int) bool {
	norm := collapseWhitespace(tail)
	n := len(norm)
	if n < minPeriod*minRepeats {
		return false
	}
	maxPeriod := min(400, n/minRepeats)
	for period := minPeriod; period <= maxPeriod; period++ {
		unit := norm[n-period:]
		matched := true
		for rep := 2; rep <= minRepeats; rep++ {
			start := n - rep*period
			if norm[start:start+period] != unit {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func extractNormalizedClauses(s string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() >= 6 {
			out = append(out, strings.TrimSpace(cur.String()))
		}
		cur.Reset()
	}
	lastSpace := true
	for i := 0; i < len(s); {
		r, sz := utf8.DecodeRuneInString(s[i:])
		i += sz
		if r == '\n' {
			flush()
			lastSpace = true
			continue
		}
		if (r == '.' || r == '!' || r == '?') && nextIsSpaceOrEnd(s, i) {
			flush()
			lastSpace = true
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(unicode.ToLower(r))
			lastSpace = false
		} else if !lastSpace && cur.Len() > 0 {
			cur.WriteByte(' ')
			lastSpace = true
		}
	}
	flush()
	return out
}

func nextIsSpaceOrEnd(s string, idx int) bool {
	if idx >= len(s) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(s[idx:])
	return unicode.IsSpace(r)
}

func clauseStemUniqueness(clauses []string) float64 {
	if len(clauses) == 0 {
		return 1.0
	}
	seen := make(map[string]struct{}, len(clauses))
	for _, c := range clauses {
		seen[firstNWords(c, 3)] = struct{}{}
	}
	return float64(len(seen)) / float64(len(clauses))
}

func windowWordTrigramUniqueness(clauses []string) float64 {
	var words []string
	for _, c := range clauses {
		words = append(words, strings.Fields(c)...)
	}
	if len(words) < 120 {
		return 1.0
	}
	return wordTrigramUniqueness(words)
}

func wordTrigramUniqueness(words []string) float64 {
	if len(words) < 3 {
		return 1.0
	}
	total := len(words) - 2
	seen := make(map[string]struct{}, total)
	for i := range total {
		seen[words[i]+" "+words[i+1]+" "+words[i+2]] = struct{}{}
	}
	return float64(len(seen)) / float64(total)
}

func normalizedWords(s string) []string {
	var out []string
	var cur strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(unicode.ToLower(r))
		} else if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func firstNWords(s string, n int) string {
	fields := strings.Fields(s)
	if len(fields) <= n {
		return strings.Join(fields, " ")
	}
	return strings.Join(fields[:n], " ")
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func tailSliceUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := alignUTF8Start(s, len(s)-maxBytes)
	return s[start:]
}

func alignUTF8Start(s string, idx int) int {
	if idx <= 0 {
		return 0
	}
	if idx >= len(s) {
		return len(s)
	}
	for idx < len(s) && !utf8.RuneStart(s[idx]) {
		idx++
	}
	return idx
}
