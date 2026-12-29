package tools

import (
	"fmt"
	"strings"
)

const (
	diffContextLines = 3
	maxDiffBytes     = 64 * 1024
)

type diffOp struct {
	kind byte // ' ', '-', '+'
	line string
}

// diffStats counts the '+'/'-' line operations produced by a unified diff.
type diffStats struct{ added, removed int }

// buildUnifiedDiff builds a concise unified diff between oldText and newText bounded to <= 64 KiB,
// returning exact line-addition/removal counts alongside the diff text in a single pass.
// BuildUnifiedDiff produces a unified diff and added/removed line counts between oldText and newText.
func BuildUnifiedDiff(relPath, oldText, newText string) (diffText string, added, removed int) {
	diff, stats := buildUnifiedDiff(relPath, oldText, newText)
	return diff, stats.added, stats.removed
}

func buildUnifiedDiff(relPath, oldText, newText string) (string, diffStats) {
	if oldText == newText {
		return "", diffStats{}
	}
	oldLines := splitLines(oldText)
	newLines := splitLines(newText)
	ops := computeLineDiff(oldLines, newLines)

	var stats diffStats
	for _, op := range ops {
		switch op.kind {
		case '+':
			stats.added++
		case '-':
			stats.removed++
		}
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "--- a/%s\n+++ b/%s\n", relPath, relPath)
	writeHunks(&sb, ops)

	out := sb.String()
	if len(out) > maxDiffBytes {
		cut := truncateUTF8(out, maxDiffBytes-48)
		return cut + "\n... [diff truncated at 64 KiB]\n", stats
	}
	return out, stats
}

// UnifiedDiff builds a concise unified diff between oldText and newText bounded to <= 64 KiB.
func UnifiedDiff(relPath, oldText, newText string) string {
	diff, _ := buildUnifiedDiff(relPath, oldText, newText)
	return diff
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.Split(s, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func computeLineDiff(a, b []string) []diffOp {
	// Trim common prefix and suffix to keep DP matrix tiny on typical single-hunk edits.
	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(a)-prefix && suffix < len(b)-prefix && a[len(a)-1-suffix] == b[len(b)-1-suffix] {
		suffix++
	}

	midA := a[prefix : len(a)-suffix]
	midB := b[prefix : len(b)-suffix]

	ops := make([]diffOp, 0, len(a)+len(b))
	for _, line := range a[:prefix] {
		ops = append(ops, diffOp{kind: ' ', line: line})
	}

	// Guard DP memory for huge edits (> 2000 differing lines fall back to delete-then-add hunk).
	if len(midA)*len(midB) > 2_000_000 {
		for _, line := range midA {
			ops = append(ops, diffOp{kind: '-', line: line})
		}
		for _, line := range midB {
			ops = append(ops, diffOp{kind: '+', line: line})
		}
	} else {
		ops = append(ops, lcsDiff(midA, midB)...)
	}

	for _, line := range a[len(a)-suffix:] {
		ops = append(ops, diffOp{kind: ' ', line: line})
	}
	return ops
}

func lcsDiff(a, b []string) []diffOp {
	n, m := len(a), len(b)
	dp := make([][]int, n+1)
	for i := range dp {
		dp[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			switch {
			case a[i] == b[j]:
				dp[i][j] = dp[i+1][j+1] + 1
			case dp[i+1][j] >= dp[i][j+1]:
				dp[i][j] = dp[i+1][j]
			default:
				dp[i][j] = dp[i][j+1]
			}
		}
	}

	ops := make([]diffOp, 0, n+m)
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			ops = append(ops, diffOp{kind: ' ', line: a[i]})
			i++
			j++
		case dp[i+1][j] >= dp[i][j+1]:
			ops = append(ops, diffOp{kind: '-', line: a[i]})
			i++
		default:
			ops = append(ops, diffOp{kind: '+', line: b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, diffOp{kind: '-', line: a[i]})
	}
	for ; j < m; j++ {
		ops = append(ops, diffOp{kind: '+', line: b[j]})
	}
	return ops
}

func writeHunks(sb *strings.Builder, ops []diffOp) {
	type span struct{ start, end int }
	var ranges []span
	for i, op := range ops {
		if op.kind == ' ' {
			continue
		}
		lo := max(0, i-diffContextLines)
		hi := min(len(ops), i+diffContextLines+1)
		if len(ranges) > 0 && lo <= ranges[len(ranges)-1].end {
			ranges[len(ranges)-1].end = hi
		} else {
			ranges = append(ranges, span{start: lo, end: hi})
		}
	}

	for _, r := range ranges {
		oldStart, newStart := 1, 1
		for i := range r.start {
			if ops[i].kind != '+' {
				oldStart++
			}
			if ops[i].kind != '-' {
				newStart++
			}
		}
		oldCount, newCount := 0, 0
		for i := r.start; i < r.end; i++ {
			if ops[i].kind != '+' {
				oldCount++
			}
			if ops[i].kind != '-' {
				newCount++
			}
		}
		fmt.Fprintf(sb, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
		for i := r.start; i < r.end; i++ {
			sb.WriteByte(ops[i].kind)
			sb.WriteString(ops[i].line)
			sb.WriteByte('\n')
		}
	}
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes || maxBytes <= 0 {
		if maxBytes <= 0 {
			return ""
		}
		return s
	}
	cut := maxBytes
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut]
}
