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

// subcommandStructuredCLIs lists CLIs whose first positional word is a real
// subcommand (as opposed to flat tools like curl/rm/python/rsync whose first
// positional word is a target, flag value, or script).
//
//nolint:gochecknoglobals // immutable curated allowlist, read-only after package init.
var subcommandStructuredCLIs = map[string]struct{}{
	"git":        {},
	"git-lfs":    {},
	"go":         {},
	"cargo":      {},
	"npm":        {},
	"pnpm":       {},
	"yarn":       {},
	"bun":        {},
	"docker":     {},
	"podman":     {},
	"brew":       {},
	"uv":         {},
	"pip":        {},
	"pip3":       {},
	"make":       {},
	"swift":      {},
	"xcodebuild": {},
	"wrangler":   {},
	"aws":        {},
	"gcloud":     {},
	"az":         {},
	"fly":        {},
	"flyctl":     {},
	"just":       {},
	"mise":       {},
	"bazel":      {},
	"cmake":      {},
	"systemctl":  {},
}

// leadingBoolFlags lists valueless global flags safe to skip before the first
// positional subcommand token. Any other leading flag without "=" fails closed
// so value-taking flags (e.g. `git -C /repo push`, `kubectl -n prod get`) can
// never turn their argument into a bogus subcommand scope.
//
//nolint:gochecknoglobals // immutable curated allowlist, read-only after package init.
var leadingBoolFlags = map[string]struct{}{
	"--no-pager": {},
	"--paginate": {},
	"--bare":     {},
	"-p":         {},
	"--quiet":    {},
	"-q":         {},
	"--verbose":  {},
	"-v":         {},
}

func isSubcommandStructuredCLI(prog string) bool {
	if _, ok := subcommandStructuredCLIs[prog]; ok {
		return true
	}
	sp, known := subcommandAwareCLIs[prog]
	return known && (len(sp.readOnly) > 0 || len(sp.destructive) > 0)
}

func extractLeadingSubcommandTokens(args []string) ([]string, bool) {
	idx := 0
	for idx < len(args) && strings.HasPrefix(args[idx], "-") {
		flag := strings.TrimSpace(args[idx])
		if strings.Contains(flag, "=") {
			idx++
			continue
		}
		if _, ok := leadingBoolFlags[flag]; ok {
			idx++
			continue
		}
		return nil, false
	}
	if idx >= len(args) {
		return nil, false
	}
	positional := positionalSubcommandArgs(args[idx:])
	return positional, len(positional) > 0
}

func isSubcommandToken(tok string) bool {
	if tok == "" || tok[0] < 'a' || tok[0] > 'z' {
		return false
	}
	for i := 1; i < len(tok); i++ {
		c := tok[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func hasDestructiveSubcommandFlag(prog string, args []string) bool {
	if prog != "git" {
		return false
	}
	for _, raw := range args {
		tok := strings.TrimSpace(raw)
		if tok == "-D" {
			return true
		}
		lower := strings.ToLower(tok)
		if strings.HasPrefix(lower, "--force=") {
			return true
		}
		switch lower {
		case "-f", "--force", "--force-with-lease", "--force-if-includes",
			"--delete", "--mirror", "--hard", "--prune":
			return true
		}
	}
	return false
}

func longestCuratedSubcommandScope(prog string, positional []string) string {
	sp, known := subcommandAwareCLIs[prog]
	if !known || (len(sp.readOnly) == 0 && len(sp.destructive) == 0) {
		return ""
	}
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
	return best
}

func simpleCallToParsed(call SimpleShellCall) ParsedShell {
	var callArgs []string
	if len(call.Args) > 1 {
		callArgs = call.Args[1:]
	}
	return ParsedShell{
		Simple:    true,
		Program:   call.Program,
		Args:      call.Args,
		Canonical: call.Canonical,
		Commands:  []string{call.Program},
		Calls:     []ShellCall{{Bin: call.Program, Args: callArgs}},
	}
}

func canApproveShellParsed(parsed ParsedShell) bool {
	return (parsed.Simple || parsed.CompoundSimple) && parsed.RedLineHit == "" && parsed.Canonical != ""
}

func compoundSubcommandScope(parsed ParsedShell) (string, bool) {
	seen := make(map[string]struct{})
	only := ""
	for _, call := range parsed.SimpleCalls {
		subParsed := simpleCallToParsed(call)
		if IsReadOnlyShellAST(call.Canonical, subParsed) {
			continue
		}
		sub, ok := SubcommandAllowScope(subParsed)
		if !ok {
			return "", false
		}
		if _, dup := seen[sub]; dup {
			continue
		}
		seen[sub] = struct{}{}
		only = sub
		if len(seen) > 1 {
			return "", false
		}
	}
	if len(seen) != 1 {
		return "", false
	}
	return only, true
}

// SubcommandAllowScope derives the subcommand scope pattern for a strictly
// simple parsed command of a curated subcommand-structured CLI, or for a
// compound-simple (&& / ;) chain containing exactly one unique non-read-only
// subcommand. It returns ok=false for red-lines, flat binaries, leading
// value-taking flags, destructive git flags, piped/redirected compounds, or
// compounds with 0 or >=2 distinct mutating subcommands.
//
// For subcommand-aware CLIs (see subcommandAwareCLIs) the longest curated
// prefix wins, so `gh pr view 123` yields "gh pr view" rather than "gh pr".
// For every other structured CLI the scope is program + first positional token,
// e.g. `git push origin main` -> "git push".
func SubcommandAllowScope(parsed ParsedShell) (pattern string, ok bool) {
	if parsed.RedLineHit != "" {
		return "", false
	}
	if !parsed.Simple {
		if parsed.CompoundSimple {
			return compoundSubcommandScope(parsed)
		}
		return "", false
	}
	if len(parsed.Args) == 0 {
		return "", false
	}
	prog := strings.ToLower(filepath.Base(strings.TrimSpace(parsed.Args[0])))
	if !isSubcommandStructuredCLI(prog) || hasDestructiveSubcommandFlag(prog, parsed.Args[1:]) {
		return "", false
	}
	positional, ok := extractLeadingSubcommandTokens(parsed.Args[1:])
	if !ok {
		return "", false
	}
	if best := longestCuratedSubcommandScope(prog, positional); best != "" {
		return best, true
	}
	if !isSubcommandToken(positional[0]) {
		return "", false
	}
	return prog + " " + positional[0], true
}

// MatchCompoundSessionAllow reports whether a compound-simple (&& / ;) chain
// is fully authorized by session allow rules: either an exact compound rule
// matches parsed.Canonical, or every literal call in parsed.SimpleCalls is
// covered by an exact rule, a subcommand rule, or (when allowReadOnlyParts is
// true) the strict AST read-only proof.
func MatchCompoundSessionAllow(sessionExact, sessionSubs []string, parsed ParsedShell, allowReadOnlyParts bool) bool {
	if !parsed.CompoundSimple || parsed.RedLineHit != "" || len(parsed.SimpleCalls) < 2 {
		return false
	}
	if matchSimpleAllow(sessionExact, parsed.Canonical) != "" {
		return true
	}
	for _, call := range parsed.SimpleCalls {
		if matchSimpleAllow(sessionExact, call.Canonical) != "" {
			continue
		}
		subParsed := simpleCallToParsed(call)
		if MatchSubcommandAllow(sessionSubs, subParsed) != "" {
			continue
		}
		if allowReadOnlyParts && IsReadOnlyShellAST(call.Canonical, subParsed) {
			continue
		}
		return false
	}
	return true
}

// MatchSubcommandAllow returns the matching subcommand scope pattern for a
// strictly simple parsed command, or "" when none matches. Matching is
// restricted to curated subcommand-structured CLIs, rejects leading value-taking
// flags and destructive git flags, and is token-anchored (no cross-space glob
// drift): the pattern's program must equal the command program and its
// remaining tokens must be a positional prefix of the command's positional args.
func MatchSubcommandAllow(patterns []string, parsed ParsedShell) string {
	if !parsed.Simple || parsed.RedLineHit != "" || len(parsed.Args) == 0 {
		return ""
	}
	prog := strings.ToLower(filepath.Base(strings.TrimSpace(parsed.Args[0])))
	if !isSubcommandStructuredCLI(prog) || hasDestructiveSubcommandFlag(prog, parsed.Args[1:]) {
		return ""
	}
	positional, ok := extractLeadingSubcommandTokens(parsed.Args[1:])
	if !ok {
		return ""
	}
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
