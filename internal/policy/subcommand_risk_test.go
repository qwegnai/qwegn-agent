package policy

import (
	"strings"
	"testing"
)

func TestClassifySubcommandRisk(t *testing.T) {
	t.Parallel()

	cases := []struct {
		bin  string
		args []string
		want subcommandRisk
		ok   bool
	}{
		{"gh", []string{"repo", "view"}, subcommandRiskReadOnly, true},
		{"gh", []string{"release", "list"}, subcommandRiskReadOnly, true},
		{"gh", []string{"pr", "view", "123"}, subcommandRiskReadOnly, true},
		{"gh", []string{"release", "create", "v1.0"}, subcommandRiskDestructive, true},
		{"gh", []string{"pr", "merge", "123"}, subcommandRiskDestructive, true},
		{"gh", []string{"api", "repos/x"}, subcommandRiskUnknown, true},
		{"gh", []string{"codespace", "create"}, subcommandRiskUnknown, true},
		{"kubectl", []string{"get", "pods"}, subcommandRiskReadOnly, true},
		{"kubectl", []string{"logs", "deploy/x"}, subcommandRiskReadOnly, true},
		{"kubectl", []string{"delete", "pod", "x"}, subcommandRiskDestructive, true},
		{"kubectl", []string{"apply", "-f", "x.yaml"}, subcommandRiskDestructive, true},
		{"helm", []string{"list"}, subcommandRiskReadOnly, true},
		{"helm", []string{"install", "rel", "chart"}, subcommandRiskDestructive, true},
		{"terraform", []string{"plan"}, subcommandRiskReadOnly, true},
		{"terraform", []string{"apply"}, subcommandRiskDestructive, true},
		{"launchctl", []string{"list"}, subcommandRiskReadOnly, true},
		{"launchctl", []string{"bootstrap", "gui/501", "com.foo"}, subcommandRiskDestructive, true},
		{"rsync", []string{"--dry-run", "src", "dst"}, subcommandRiskReadOnly, true},
		{"rsync", []string{"src", "dst"}, subcommandRiskDestructive, true},
		{"ssh", []string{"host"}, subcommandRiskUnknown, false},
		{"git", []string{"push"}, subcommandRiskUnknown, false},
	}
	for _, tc := range cases {
		t.Run(tc.bin+" "+strings.Join(tc.args, " "), func(t *testing.T) {
			t.Parallel()
			got, ok := classifySubcommandRisk(tc.bin, tc.args)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("classifySubcommandRisk(%q, %v) = (%v, %v), want (%v, %v)", tc.bin, tc.args, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestMatchAutopilotHighRiskShellSubcommandAware(t *testing.T) {
	t.Parallel()

	cases := []struct {
		cmd      string
		highRisk bool
	}{
		{"gh repo view --json name", false},
		{"gh release list", false},
		{"gh release create v1.0", true},
		{"gh pr merge 123", true},
		{"gh api repos/x", false}, // unknown clears the sniff; Full Access fails closed separately
		{"gh repo view | head -5", false},
		{"kubectl get pods", false},
		{"kubectl delete pod x", true},
		{"helm list", false},
		{"helm install rel chart", true},
		{"terraform plan", false},
		{"terraform apply", true},
		{"launchctl list", false},
		{"launchctl bootstrap gui/501 com.foo", true},
		{"rsync --dry-run src dst", false},
		{"rsync src dst", true},
		{"git push origin main", true},
		{"ssh user@host", true},
	}
	for _, tc := range cases {
		t.Run(tc.cmd, func(t *testing.T) {
			t.Parallel()
			parsed, err := ParseShellCommandWithHome(tc.cmd, "")
			if err != nil {
				t.Fatalf("ParseShellCommandWithHome(%q): %v", tc.cmd, err)
			}
			got := matchAutopilotHighRiskShell(tc.cmd, parsed)
			if (got != "") != tc.highRisk {
				t.Fatalf("matchAutopilotHighRiskShell(%q) = %q, want highRisk=%v", tc.cmd, got, tc.highRisk)
			}
		})
	}
}

func TestHasUnknownSubcommandCall(t *testing.T) {
	t.Parallel()

	cases := []struct {
		cmd  string
		want bool
	}{
		{"gh api repos/x", true},
		{"gh repo view", false},
		{"gh release create v1", false},
		{"kubectl get pods", false},
		{"kubectl -n foo get pods", true}, // global flag value defeats positional anchoring
		{"git push", false},
		{"gh repo view | head -5", false},
	}
	for _, tc := range cases {
		t.Run(tc.cmd, func(t *testing.T) {
			t.Parallel()
			parsed, err := ParseShellCommandWithHome(tc.cmd, "")
			if err != nil {
				t.Fatalf("ParseShellCommandWithHome(%q): %v", tc.cmd, err)
			}
			if got := hasUnknownSubcommandCall(parsed); got != tc.want {
				t.Fatalf("hasUnknownSubcommandCall(%q) = %v, want %v", tc.cmd, got, tc.want)
			}
		})
	}
}
