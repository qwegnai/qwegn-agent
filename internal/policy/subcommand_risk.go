package policy

import (
	"path/filepath"
	"slices"
	"strings"
)

// subcommandRisk classifies one invocation of a subcommand-aware CLI.
type subcommandRisk int

const (
	// subcommandRiskUnknown means the subcommand is absent from the curated
	// read-only and destructive sets. Interactive modes fall through to the
	// Decision Model; Full Access fails closed to Ask.
	subcommandRiskUnknown subcommandRisk = iota
	subcommandRiskReadOnly
	subcommandRiskDestructive
)

// subcommandPolicy is the curated per-binary knowledge of which subcommands are
// provably read-only and which are destructive/irreversible. Binaries absent
// from subcommandAwareCLIs keep the flat binary-level treatment in
// autopilotHighRiskCommandReason.
type subcommandPolicy struct {
	readOnly     [][]string     // Positional subcommand prefixes proven read-only.
	destructive  [][]string     // Positional subcommand prefixes proven destructive.
	flagReadOnly []string       // Flags that make the invocation read-only (rsync --dry-run).
	defaultRisk  subcommandRisk // Risk when no rule matches.
}

// subcommandAwareCLIs covers CLIs whose risk depends on the subcommand rather
// than the binary alone. The sets are deliberately conservative: only
// unambiguously read-only subcommands are listed, and anything unlisted falls
// through to the Decision Model (interactive modes) or Ask (Full Access).
// Global flags that take values (gh -R, kubectl -n) are not skipped, so
// invocations using them classify as unknown and get model screening.
//
//nolint:gochecknoglobals // immutable curated policy table, read-only after package init.
var subcommandAwareCLIs = map[string]subcommandPolicy{
	"gh": {
		readOnly: [][]string{
			{"repo", "view"},
			{"release", "list"},
			{"run", "list"},
			{"run", "view"},
			{"pr", "view"},
			{"pr", "list"},
			{"pr", "status"},
			{"pr", "diff"},
			{"search", "repos"},
			{"search", "issues"},
		},
		destructive: [][]string{
			{"release", "create"},
			{"release", "delete"},
			{"pr", "merge"},
			{"pr", "close"},
			{"pr", "reopen"},
			{"repo", "create"},
			{"repo", "delete"},
			{"repo", "archive"},
			{"run", "rerun"},
			{"run", "cancel"},
			{"workflow", "run"},
			{"workflow", "disable"},
			{"gist", "create"},
			{"gist", "edit"},
			{"gist", "delete"},
			{"secret", "set"},
			{"secret", "delete"},
		},
	},
	"kubectl": {
		readOnly: [][]string{
			{"get"},
			{"describe"},
			{"logs"},
			{"top"},
			{"explain"},
			{"api-resources"},
			{"api-versions"},
			{"cluster-info"},
			{"version"},
			{"config", "view"},
			{"config", "current-context"},
			{"auth", "can-i"},
		},
		destructive: [][]string{
			{"delete"},
			{"apply"},
			{"create"},
			{"edit"},
			{"patch"},
			{"replace"},
			{"scale"},
			{"exec"},
			{"rollout"},
			{"cordon"},
			{"uncordon"},
			{"drain"},
			{"label"},
			{"annotate"},
			{"taint"},
			{"run"},
			{"expose"},
		},
	},
	"helm": {
		readOnly: [][]string{
			{"list"}, {"status"}, {"get"}, {"version"}, {"env"},
		},
		destructive: [][]string{
			{"install"}, {"upgrade"}, {"uninstall"}, {"rollback"},
		},
	},
	"terraform": {
		readOnly: [][]string{
			{"plan"},
			{"output"},
			{"show"},
			{"validate"},
			{"version"},
			{"state", "list"},
		},
		destructive: [][]string{
			{"apply"}, {"destroy"}, {"import"},
		},
	},
	"launchctl": {
		readOnly: [][]string{
			{"list"}, {"print"}, {"help"},
		},
		destructive: [][]string{
			{"bootstrap"},
			{"bootout"},
			{"kill"},
			{"remove"},
			{"load"},
			{"unload"},
			{"enable"},
			{"disable"},
			{"start"},
			{"stop"},
		},
	},
	"rsync": {
		flagReadOnly: []string{"--dry-run", "-n"},
		defaultRisk:  subcommandRiskDestructive,
	},
}

// classifySubcommandRisk returns the curated risk of one subcommand-aware CLI
// invocation. ok is false when the binary is not subcommand-aware, in which
// case the caller falls back to the flat binary-level high-risk list.
func classifySubcommandRisk(bin string, args []string) (risk subcommandRisk, ok bool) {
	policy, known := subcommandAwareCLIs[bin]
	if !known {
		return subcommandRiskUnknown, false
	}
	positional := positionalSubcommandArgs(args)
	for _, prefix := range policy.destructive {
		if hasSubcommandPrefix(positional, prefix) {
			return subcommandRiskDestructive, true
		}
	}
	for _, prefix := range policy.readOnly {
		if hasSubcommandPrefix(positional, prefix) {
			return subcommandRiskReadOnly, true
		}
	}
	for _, flag := range policy.flagReadOnly {
		if slices.Contains(args, flag) {
			return subcommandRiskReadOnly, true
		}
	}
	return policy.defaultRisk, true
}

// positionalSubcommandArgs drops flag tokens so subcommand prefixes can be
// matched against the positional words only. Prefix matching is anchored at
// index 0, so mid-command flag values cannot create false matches.
func positionalSubcommandArgs(args []string) []string {
	positional := make([]string, 0, len(args))
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		positional = append(positional, strings.ToLower(strings.TrimSpace(a)))
	}
	return positional
}

func hasSubcommandPrefix(positional, prefix []string) bool {
	if len(positional) < len(prefix) {
		return false
	}
	for i, want := range prefix {
		if positional[i] != want {
			return false
		}
	}
	return true
}

// hasUnknownSubcommandCall reports whether any AST call invokes a
// subcommand-aware CLI with a subcommand that is neither curated read-only
// nor curated destructive.
func hasUnknownSubcommandCall(parsed ParsedShell) bool {
	for _, call := range parsed.Calls {
		bin := strings.ToLower(filepath.Base(strings.TrimSpace(call.Bin)))
		if risk, ok := classifySubcommandRisk(bin, call.Args); ok && risk == subcommandRiskUnknown {
			return true
		}
	}
	return false
}
