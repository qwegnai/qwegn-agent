package policy

import (
	"path/filepath"
	"strings"
)

// ApprovalScope is a user-selectable session-approval scope candidate exposed on
// approval cards. Level "exact" carries the canonical command string; level
// "subcommand" carries a narrower "bin sub..." scope that generalizes to sibling
// invocations of the same CLI subcommand.
type ApprovalScope struct {
	Level   string // "exact" | "subcommand"
	Pattern string
}

// SubcommandAllowScope derives the subcommand scope pattern for a strictly
// simple parsed command. It returns ok=false for compound commands, red-lines,
// or when no positional subcommand token exists.
//
// For subcommand-aware CLIs (see subcommandAwareCLIs) the longest curated
// prefix wins, so `gh pr view 123` yields "gh pr view" rather than "gh pr".
// For every other binary the scope is program + first positional token,
// e.g. `git push origin main` -> "git push".
func SubcommandAllowScope(parsed ParsedShell) (pattern string, ok bool) {
	if !parsed.Simple || parsed.RedLineHit != "" || len(parsed.Args) == 0 {
		return "", false
	}
	prog := strings.ToLower(filepath.Base(strings.TrimSpace(parsed.Args[0])))
	args := parsed.Args[1:]
	positional := positionalSubcommandArgs(args)
	if len(positional) == 0 {
		return "", false
	}
	if sp, known := subcommandAwareCLIs[prog]; known {
		candidates := make([][]string, 0, len(sp.destructive)+len(sp.readOnly))
		candidates = append(candidates, sp.destructive...)
		candidates = append(candidates, sp.readOnly...)
		best := ""
		for _, prefix := range candidates {
			if !hasSubcommandPrefix(positional, prefix) {
				continue
			}
			if cand := prog + " " + strings.Join(prefix, " "); len(cand) > len(best) {
				best = cand
			}
		}
		if best != "" {
			return best, true
		}
	}
	return prog + " " + positional[0], true
}

// MatchSubcommandAllow returns the matching subcommand scope pattern for a
// strictly simple parsed command, or "" when none matches. Matching is
// token-anchored (no cross-space glob drift): the pattern's program must
// equal the command program and its remaining tokens must be a positional
// prefix of the command's positional args.
func MatchSubcommandAllow(patterns []string, parsed ParsedShell) string {
	if !parsed.Simple || parsed.RedLineHit != "" {
		return ""
	}
	prog := strings.ToLower(filepath.Base(strings.TrimSpace(parsed.Args[0])))
	positional := positionalSubcommandArgs(parsed.Args[1:])
	for _, pat := range patterns {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		tokens := strings.Fields(strings.ToLower(pat))
		if len(tokens) == 0 || tokens[0] != prog {
			continue
		}
		if len(tokens) == 1 {
			// Program-only pattern: intentionally too broad to auto-allow.
			continue
		}
		if hasSubcommandPrefix(positional, tokens[1:]) {
			return pat
		}
	}
	return ""
}
