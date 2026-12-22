package vault

import "sort"

// acNode is one state in a pure-Go byte-level Aho-Corasick automaton.
type acNode struct {
	next   map[byte]int
	fail   int
	maxLen int // longest pattern ending at this state (0 if none)
}

// acMatcher performs single-pass O(N) multi-pattern matching, returning non-overlapping
// longest-match byte spans.
type acMatcher struct {
	nodes  []acNode
	maxLen int
}

func newACMatcher(patterns [][]byte) *acMatcher {
	m := &acMatcher{
		nodes: []acNode{{next: make(map[byte]int)}},
	}
	for _, p := range patterns {
		m.insertPattern(p)
	}
	m.buildFailureLinks()
	return m
}

func (m *acMatcher) insertPattern(p []byte) {
	if len(p) == 0 {
		return
	}
	m.maxLen = max(m.maxLen, len(p))
	cur := 0
	for _, b := range p {
		nxt, ok := m.nodes[cur].next[b]
		if !ok {
			nxt = len(m.nodes)
			m.nodes = append(m.nodes, acNode{next: make(map[byte]int)})
			m.nodes[cur].next[b] = nxt
		}
		cur = nxt
	}
	m.nodes[cur].maxLen = max(m.nodes[cur].maxLen, len(p))
}

func (m *acMatcher) buildFailureLinks() {
	queue := make([]int, 0, len(m.nodes))
	for _, nxt := range m.nodes[0].next {
		queue = append(queue, nxt)
	}
	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		for b, v := range m.nodes[u].next {
			f := m.stepFail(m.nodes[u].fail, b)
			if nxt, ok := m.nodes[f].next[b]; ok && nxt != v {
				m.nodes[v].fail = nxt
			}
			m.nodes[v].maxLen = max(m.nodes[v].maxLen, m.nodes[m.nodes[v].fail].maxLen)
			queue = append(queue, v)
		}
	}
}

func (m *acMatcher) stepFail(state int, b byte) int {
	for state > 0 {
		if _, ok := m.nodes[state].next[b]; ok {
			break
		}
		state = m.nodes[state].fail
	}
	return state
}

type byteSpan struct {
	start int
	end   int
}

func (m *acMatcher) hasMatch(data []byte) bool {
	if m == nil || len(m.nodes) <= 1 || len(data) == 0 {
		return false
	}
	state := 0
	for _, b := range data {
		for state > 0 {
			if _, ok := m.nodes[state].next[b]; ok {
				break
			}
			state = m.nodes[state].fail
		}
		if nxt, ok := m.nodes[state].next[b]; ok {
			state = nxt
		}
		if m.nodes[state].maxLen > 0 {
			return true
		}
	}
	return false
}

// findSpans returns merged, non-overlapping matched byte ranges sorted by start.
func (m *acMatcher) findSpans(data []byte) []byteSpan {
	if m == nil || len(m.nodes) <= 1 || len(data) == 0 {
		return nil
	}
	var raw []byteSpan
	state := 0
	for i, b := range data {
		state = m.stepFail(state, b)
		if nxt, ok := m.nodes[state].next[b]; ok {
			state = nxt
		}
		if ml := m.nodes[state].maxLen; ml > 0 {
			raw = append(raw, byteSpan{start: i - ml + 1, end: i + 1})
		}
	}
	return mergeSpans(raw)
}

func mergeSpans(raw []byteSpan) []byteSpan {
	if len(raw) <= 1 {
		return raw
	}
	sort.Slice(raw, func(i, j int) bool {
		if raw[i].start != raw[j].start {
			return raw[i].start < raw[j].start
		}
		return raw[i].end > raw[j].end
	})
	merged := raw[:1]
	for _, sp := range raw[1:] {
		last := &merged[len(merged)-1]
		if sp.start <= last.end {
			last.end = max(last.end, sp.end)
			continue
		}
		merged = append(merged, sp)
	}
	return merged
}

func (m *acMatcher) replaceAll(data, replacement []byte) []byte {
	spans := m.findSpans(data)
	if len(spans) == 0 {
		return data
	}
	out := make([]byte, 0, len(data))
	pos := 0
	for _, sp := range spans {
		out = append(out, data[pos:sp.start]...)
		out = append(out, replacement...)
		pos = sp.end
	}
	out = append(out, data[pos:]...)
	return out
}
