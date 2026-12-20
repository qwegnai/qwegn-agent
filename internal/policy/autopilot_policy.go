package policy

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var (
	reAutopilotGitPush     = regexp.MustCompile(`(^|[;&|\s])git\s+push(\s|$)`)
	reAutopilotGitReset    = regexp.MustCompile(`(^|[;&|\s])git\s+reset\s+[^\n;|&]*--hard(\s|$)`)
	reAutopilotGitClean    = regexp.MustCompile(`(^|[;&|\s])git\s+clean\s+[^\n;|&]*(-\w*f|--force)`)
	reAutopilotGitDiscard  = regexp.MustCompile(`(^|[;&|\s])git\s+(checkout\s+--\s+\.|restore\s+\.)(\s|$)`)
	reAutopilotGitBranchD  = regexp.MustCompile(`(^|[;&|\s])git\s+branch\s+[^\n;|&]*-D(\s|$)`)
	reAutopilotRmGit       = regexp.MustCompile(`(^|[;&|\s])rm\s+[^\n;|&]*(^|[\s/])\.git(/|\s|$)`)
	reAutopilotPkgPublish  = regexp.MustCompile(`(^|[;&|\s])(npm|pnpm|yarn|cargo)\s+publish(\s|$)`)
	reAutopilotTwineUpload = regexp.MustCompile(`(^|[;&|\s])twine\s+upload(\s|$)`)
	reAutopilotDockerRm    = regexp.MustCompile(`(^|[;&|\s])docker\s+(rm|rmi|push|system\s+prune)(\s|$)`)
	reAutopilotBrewUninst  = regexp.MustCompile(`(^|[;&|\s])brew\s+uninstall(\s|$)`)
	reAutopilotHTTPWrite   = regexp.MustCompile(`(^|[;&|\s])(curl|wget)\s+[^\n;|&]*(-X\s*(POST|PUT|DELETE|PATCH)|--data|--upload-file|\s-[dFT]\s)`)
	reAutopilotDropSQL     = regexp.MustCompile(`\b(drop\s+table|drop\s+database|truncate\s+table)\b`)
)

func autopilotHighRiskCommandReason(base string) (string, bool) {
	switch base {
	case "ssh":
		return "remote SSH connection requires approval", true
	case "scp":
		return "remote SCP transfer requires approval", true
	case "sftp":
		return "remote SFTP transfer requires approval", true
	case "nc":
		return "raw network socket tool nc requires approval", true
	case "ncat":
		return "raw network socket tool ncat requires approval", true
	default:
		return "", false
	}
}

// subcommandDestructiveReason names the destructive subcommand class for
// approval cards produced by the subcommand-aware sniff.
func subcommandDestructiveReason(bin string) string {
	switch bin {
	case "gh":
		return "GitHub CLI destructive subcommand requires approval"
	case "kubectl":
		return "kubectl destructive cluster operation requires approval"
	case "helm":
		return "helm destructive release operation requires approval"
	case "terraform":
		return "terraform destructive infrastructure operation requires approval"
	case "launchctl":
		return "launchctl destructive service control requires approval"
	case "rsync":
		return "rsync transfer requires approval"
	default:
		return bin + " destructive subcommand requires approval"
	}
}

func matchAutopilotHighRiskRegex(norm string) string {
	checks := []struct {
		reason string
		re     *regexp.Regexp
	}{
		{"git push requires approval", reAutopilotGitPush},
		{"git reset --hard requires approval", reAutopilotGitReset},
		{"git clean -f requires approval", reAutopilotGitClean},
		{"git checkout/restore discarding workspace changes requires approval", reAutopilotGitDiscard},
		{"git branch -D force-delete requires approval", reAutopilotGitBranchD},
		{"removing .git directory requires approval", reAutopilotRmGit},
		{"package publish requires approval", reAutopilotPkgPublish},
		{"twine upload requires approval", reAutopilotTwineUpload},
		{"destructive or remote docker command requires approval", reAutopilotDockerRm},
		{"brew uninstall requires approval", reAutopilotBrewUninst},
		{"HTTP write or upload via curl/wget requires approval", reAutopilotHTTPWrite},
		{"destructive SQL statement requires approval", reAutopilotDropSQL},
	}
	for _, entry := range checks {
		if entry.re.MatchString(norm) {
			return entry.reason
		}
	}
	return ""
}

// matchAutopilotHighRiskShell returns an approval reason when an unattended Autopilot shell
// command targets remote systems, publishes packages, or performs destructive/irreversible ops.
// Subcommand-aware CLIs (gh, kubectl, helm, terraform, launchctl, rsync) are classified by
// subcommand: curated read-only subcommands clear the sniff, curated destructive subcommands
// and unclassified ones with a destructive default (rsync) stop for approval, and unclassified
// subcommands otherwise fall through to the Decision Model (interactive modes) or fail closed
// (Full Access, via hasUnknownSubcommandCall).
func matchAutopilotHighRiskShell(rawCmd string, parsed ParsedShell) string {
	for _, call := range parsed.Calls {
		base := strings.ToLower(filepath.Base(strings.TrimSpace(call.Bin)))
		if risk, ok := classifySubcommandRisk(base, call.Args); ok {
			if risk == subcommandRiskDestructive {
				return fmt.Sprintf("Autopilot confirmation: %s (%q)", subcommandDestructiveReason(base), base)
			}
			continue
		}
		if msg, ok := autopilotHighRiskCommandReason(base); ok {
			return fmt.Sprintf("Autopilot confirmation: %s (%q)", msg, base)
		}
	}
	norm := strings.Join(strings.Fields(strings.ToLower(rawCmd)), " ")
	if reason := matchAutopilotHighRiskRegex(norm); reason != "" {
		return "Autopilot confirmation: " + reason
	}
	if hasProtectedGitRm(parsed) {
		return "Autopilot confirmation: removing .git metadata requires approval"
	}
	return ""
}

func hasProtectedGitRm(parsed ParsedShell) bool {
	if !parsed.Simple || strings.ToLower(parsed.Program) != "rm" {
		return false
	}
	return slices.ContainsFunc(parsed.Args[1:], func(arg string) bool {
		clean := strings.TrimRight(filepath.Clean(strings.TrimSpace(arg)), "/")
		return clean == ".git" || strings.HasSuffix(clean, "/.git")
	})
}
