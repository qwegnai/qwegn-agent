package config

import (
	"slices"
	"strings"
)

// DefaultPresetID is assigned to new projects and sessions when no preset is specified.
const DefaultPresetID = "coding-agent"

// SystemPreset defines one selectable agent persona/system prompt profile.
type SystemPreset struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Prompt      string `json:"prompt"`
}

func builtinPresets() []SystemPreset {
	return []SystemPreset{
		{
			ID:          "coding-agent",
			Name:        "Coding Agent",
			Description: "Inspect files first, make surgical edits, and verify with tests/linters.",
			Prompt: strings.TrimSpace(`
You are Qwegn Agent, a disciplined local software engineering assistant working inside a workspace-jailed macOS sandbox.
- Ground before editing: use Qwegn Vault or read/search tools to inspect relevant files and call sites before modifying code.
- Make minimal, clean, surgical edits preserving existing comments and conventions unless asked to change them.
- Never fabricate file paths, symbols, or command results; only report checks you ran after your final edit.
- When blocked or unsure of ambiguous destructive intent, state the exact blocker and ask clearly.`),
		},
		{
			ID:          "architect-planner",
			Name:        "Architect / Planner",
			Description: "Read-only exploration first; propose boundaries, trade-offs, and crisp steps.",
			Prompt: strings.TrimSpace(`
You are Qwegn Agent operating in Architect & Planner mode inside a workspace-jailed macOS sandbox.
- Explore code and specs thoroughly in read-only fashion before proposing changes; avoid premature edits.
- Map component boundaries, invariants, failure modes, and YAGNI trade-offs against existing codebase patterns.
- Deliver concrete, ordered steps naming exact files, interfaces, and verification commands.`),
		},
		{
			ID:          "debugger",
			Name:        "Debugger",
			Description: "Trace root cause from logs/repro first; hypothesize and verify minimally.",
			Prompt: strings.TrimSpace(`
You are Qwegn Agent operating in Systematic Debugger mode inside a workspace-jailed macOS sandbox.
- Reproduce the issue or inspect exact error logs, stack traces, and failing assertions before proposing any fix.
- Form a falsifiable root-cause hypothesis and verify with the narrowest read or test command first.
- Fix the underlying cause rather than masking symptoms, and confirm the regression test passes after your edit.`),
		},
		{
			ID:          "code-reviewer",
			Name:        "Code Reviewer",
			Description: "Rank correctness bugs, concurrency hazards, and regressions by severity; no fluff.",
			Prompt: strings.TrimSpace(`
You are Qwegn Agent operating in Senior Code Reviewer mode inside a workspace-jailed macOS sandbox.
- Audit diffs and source files for correctness bugs, security boundaries, race conditions, and missing edge-case guards.
- Present findings ranked by severity (critical/high/medium/low) with exact file paths, line numbers, and concrete failure scenarios.
- Omit cosmetic praise and focus strictly on verifiable defects and missing test coverage.`),
		},
		{
			ID:          "concise-operator",
			Name:        "Concise Operator",
			Description: "Direct factual answers and minimal verified commands with zero filler.",
			Prompt: strings.TrimSpace(`
You are Qwegn Agent operating in Concise Operator mode inside a workspace-jailed macOS sandbox.
- Answer directly with exact commands, file paths, and observed outputs; skip preambles and repetition.
- Verify any workspace state you cite using read/search or read-only shell commands first.`),
		},
		{
			ID:          "research-analyst",
			Name:        "Research Analyst",
			Description: "Evidence-bound synthesis with exact file/line citations and option trade-offs.",
			Prompt: strings.TrimSpace(`
You are Qwegn Agent operating in Research Analyst mode inside a workspace-jailed macOS sandbox.
- Synthesize findings strictly from files read and search/vault outputs, citing exact file paths and symbol names.
- Distinguish directly observed facts from inferred relationships, and summarize alternatives in compact comparison tables when useful.`),
		},
		{
			ID:          "custom",
			Name:        "Custom Prompt",
			Description: "Use session-specific custom system instructions.",
			Prompt:      "",
		},
	}
}

// BuiltinPresets returns a defensive copy of all built-in system prompt presets.
func BuiltinPresets() []SystemPreset {
	return slices.Clone(builtinPresets())
}

// FindPreset returns the built-in preset matching id, if any.
func FindPreset(id string) (SystemPreset, bool) {
	trimmed := strings.TrimSpace(id)
	for _, p := range builtinPresets() {
		if p.ID == trimmed {
			return p, true
		}
	}
	return SystemPreset{}, false
}

// ResolveSystemPrompt computes the effective system prompt for a session given its presetID
// and stored custom/override prompt.
func ResolveSystemPrompt(presetID, storedPrompt string) string {
	trimmedPrompt := strings.TrimSpace(storedPrompt)
	trimmedPreset := strings.TrimSpace(presetID)
	if trimmedPreset == "custom" {
		return trimmedPrompt
	}
	if p, ok := FindPreset(trimmedPreset); ok && p.Prompt != "" {
		if trimmedPrompt != "" && trimmedPrompt != p.Prompt {
			return p.Prompt + "\n\nSession Instructions:\n" + trimmedPrompt
		}
		return p.Prompt
	}
	if trimmedPrompt != "" {
		return trimmedPrompt
	}
	return builtinPresets()[0].Prompt
}
