package policy

import (
	"context"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
)

type vaultTestSettingsProvider struct {
	s config.Settings
}

func (p vaultTestSettingsProvider) Get() config.Settings { return p.s }

type fakeGuardClient struct {
	resp engine.GuardResponse
	err  error
}

func (f fakeGuardClient) Guard(_ context.Context, _ engine.GuardRequest) (engine.GuardResponse, error) {
	return f.resp, f.err
}

func newSecretTestEvaluator(t *testing.T, allowUnattendedEnv bool, guard GuardClient) *Evaluator {
	t.Helper()
	s := config.DefaultSettings("")
	s.Locked.AllowUnattendedEnvSecrets = allowUnattendedEnv
	ev, err := NewEvaluator(vaultTestSettingsProvider{s: s}, guard)
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	return ev
}

func testSecretsMeta() map[string]SecretMeta {
	return map[string]SecretMeta{
		"GH_TOKEN": {
			Name:         "GH_TOKEN",
			ExposureMode: "http",
			AllowedHosts: []string{"api.github.com", "*.example.com"},
		},
		"PIPE_TOK": {
			Name:         "PIPE_TOK",
			ExposureMode: "pipe_fd",
			AllowedBins:  []string{"gh", "curl"},
		},
		"ENV_TOK": {
			Name:         "ENV_TOK",
			ExposureMode: "env",
			AllowedBins:  []string{"gh", "git"},
		},
	}
}

func TestVaultHTTPPolicyAndReadOnlyParity(t *testing.T) {
	t.Parallel()
	ev := newSecretTestEvaluator(t, false, nil)
	ctx := context.Background()
	meta := testSecretsMeta()

	tests := []struct {
		name      string
		req       EvalRequest
		wantDec   Decision
		wantCode  string
		wantAllow string
	}{
		{
			name: "interactive ask without grant",
			req: EvalRequest{
				Mode:        config.ModeSandboxAuto,
				ToolName:    "vault_http",
				Mutating:    true,
				ArgsJSON:    `{"secret":"GH_TOKEN","method":"GET","url":"https://api.github.com/repos/a/b"}`,
				SecretsMeta: meta,
			},
			wantDec:   DecisionAsk,
			wantAllow: "secret:GH_TOKEN:http:api.github.com:GET:/repos/a/b",
		},
		{
			name: "interactive allow with session secret grant",
			req: EvalRequest{
				Mode:                config.ModeSandboxAuto,
				ToolName:            "vault_http",
				Mutating:            true,
				ArgsJSON:            `{"secret":"GH_TOKEN","method":"POST","url":"https://api.example.com/v1/items"}`,
				SecretsMeta:         meta,
				SessionSecretGrants: []string{"GH_TOKEN"},
			},
			wantDec: DecisionAllow,
		},
		{
			name: "interactive path-prefix grant matches deeper path",
			req: EvalRequest{
				Mode:              config.ModeSandboxAuto,
				ToolName:          "vault_http",
				Mutating:          true,
				ArgsJSON:          `{"secret":"GH_TOKEN","method":"GET","url":"https://api.github.com/repos/a/b/pulls"}`,
				SecretsMeta:       meta,
				SessionAllowRules: []string{"secret:GH_TOKEN:http:api.github.com:GET:/repos/a/"},
			},
			wantDec: DecisionAllow,
		},
		{
			name: "read-only allows GET with grant",
			req: EvalRequest{
				Mode:                config.ModeReadOnly,
				ToolName:            "vault_http",
				Mutating:            true,
				ArgsJSON:            `{"secret":"GH_TOKEN","method":"GET","url":"https://api.github.com/user"}`,
				SecretsMeta:         meta,
				SessionSecretGrants: []string{"GH_TOKEN"},
			},
			wantDec: DecisionAllow,
		},
		{
			name: "read-only denies POST",
			req: EvalRequest{
				Mode:                config.ModeReadOnly,
				ToolName:            "vault_http",
				Mutating:            true,
				ArgsJSON:            `{"secret":"GH_TOKEN","method":"POST","url":"https://api.github.com/user"}`,
				SecretsMeta:         meta,
				SessionSecretGrants: []string{"GH_TOKEN"},
			},
			wantDec:  DecisionDeny,
			wantCode: "READ_ONLY_MODE",
		},
		{
			name: "multi-label wildcard host denied",
			req: EvalRequest{
				Mode:        config.ModeSandboxAuto,
				ToolName:    "vault_http",
				Mutating:    true,
				ArgsJSON:    `{"secret":"GH_TOKEN","method":"GET","url":"https://a.b.example.com/x"}`,
				SecretsMeta: meta,
			},
			wantDec:  DecisionDeny,
			wantCode: "POLICY_DENIED",
		},
		{
			name: "apex does not match wildcard",
			req: EvalRequest{
				Mode:        config.ModeSandboxAuto,
				ToolName:    "vault_http",
				Mutating:    true,
				ArgsJSON:    `{"secret":"GH_TOKEN","method":"GET","url":"https://example.com/x"}`,
				SecretsMeta: meta,
			},
			wantDec:  DecisionDeny,
			wantCode: "POLICY_DENIED",
		},
		{
			name: "non-443 port denied",
			req: EvalRequest{
				Mode:        config.ModeSandboxAuto,
				ToolName:    "vault_http",
				Mutating:    true,
				ArgsJSON:    `{"secret":"GH_TOKEN","method":"GET","url":"https://api.github.com:8443/user"}`,
				SecretsMeta: meta,
			},
			wantDec:  DecisionDeny,
			wantCode: "POLICY_DENIED",
		},
		{
			name: "userinfo denied",
			req: EvalRequest{
				Mode:        config.ModeSandboxAuto,
				ToolName:    "vault_http",
				Mutating:    true,
				ArgsJSON:    `{"secret":"GH_TOKEN","method":"GET","url":"https://user:pass@api.github.com/user"}`,
				SecretsMeta: meta,
			},
			wantDec:  DecisionDeny,
			wantCode: "POLICY_DENIED",
		},
		{
			name: "unattended without binding denied",
			req: EvalRequest{
				Mode:        config.ModeSandboxAuto,
				Unattended:  true,
				ToolName:    "vault_http",
				Mutating:    true,
				ArgsJSON:    `{"secret":"GH_TOKEN","method":"GET","url":"https://api.github.com/user"}`,
				SecretsMeta: meta,
			},
			wantDec:  DecisionDeny,
			wantCode: ErrCodeUnattendedSecretDenied,
		},
		{
			name: "unattended with binding and promoted grant allowed",
			req: EvalRequest{
				Mode:              config.ModeSandboxAuto,
				Unattended:        true,
				ToolName:          "vault_http",
				Mutating:          true,
				ArgsJSON:          `{"secret":"GH_TOKEN","method":"GET","url":"https://api.github.com/repos/org/r"}`,
				SecretsMeta:       meta,
				BoundSecrets:      []string{"GH_TOKEN"},
				SessionAllowRules: []string{"secret:GH_TOKEN:http:api.github.com:GET:/repos/org/"},
			},
			wantDec: DecisionAllow,
		},
		{
			name: "reserved secret name denied",
			req: EvalRequest{
				Mode:        config.ModeSandboxAuto,
				ToolName:    "vault_http",
				Mutating:    true,
				ArgsJSON:    `{"secret":"PATH","method":"GET","url":"https://api.github.com/user"}`,
				SecretsMeta: meta,
			},
			wantDec:  DecisionDeny,
			wantCode: "SECRET_KEY_RESERVED",
		},
		{
			name: "request_secret interactive allowed",
			req: EvalRequest{
				Mode:     config.ModeReadOnly,
				ToolName: "request_secret",
				Mutating: true,
			},
			wantDec: DecisionAllow,
		},
		{
			name: "request_secret unattended denied",
			req: EvalRequest{
				Mode:       config.ModeSandboxAuto,
				Unattended: true,
				ToolName:   "request_secret",
				Mutating:   true,
			},
			wantDec:  DecisionDeny,
			wantCode: ErrCodeUnattendedNoUserPresent,
		},
		{
			name: "vault_list_secrets allowed in read-only",
			req: EvalRequest{
				Mode:     config.ModeReadOnly,
				ToolName: "vault_list_secrets",
				Mutating: false,
			},
			wantDec: DecisionAllow,
		},
	}

	batchReqs := make([]EvalRequest, 0, len(tests))
	for _, tc := range tests {
		batchReqs = append(batchReqs, tc.req)
		got, err := ev.Evaluate(ctx, tc.req)
		if err != nil {
			t.Fatalf("%s: Evaluate error: %v", tc.name, err)
		}
		if got.Decision != tc.wantDec {
			t.Errorf("%s: got decision %v, want %v (reason=%q code=%q)", tc.name, got.Decision, tc.wantDec, got.Reason, got.ErrorCode)
		}
		if tc.wantCode != "" && got.ErrorCode != tc.wantCode {
			t.Errorf("%s: got code %q, want %q", tc.name, got.ErrorCode, tc.wantCode)
		}
		if tc.wantAllow != "" && got.AllowPattern != tc.wantAllow {
			t.Errorf("%s: got allow_pattern %q, want %q", tc.name, got.AllowPattern, tc.wantAllow)
		}
	}

	batchGot, err := ev.EvaluateBatch(ctx, batchReqs)
	if err != nil {
		t.Fatalf("EvaluateBatch error: %v", err)
	}
	for i, tc := range tests {
		if batchGot[i].Decision != tc.wantDec {
			t.Errorf("batch %s: got decision %v, want %v (reason=%q)", tc.name, batchGot[i].Decision, tc.wantDec, batchGot[i].Reason)
		}
		if tc.wantCode != "" && batchGot[i].ErrorCode != tc.wantCode {
			t.Errorf("batch %s: got code %q, want %q", tc.name, batchGot[i].ErrorCode, tc.wantCode)
		}
	}
}

func TestRunShellWithSecretsASTAndUnattended(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	meta := testSecretsMeta()
	degradedGuard := fakeGuardClient{resp: engine.GuardResponse{}} // unloaded sidecar
	ev := newSecretTestEvaluator(t, false, degradedGuard)

	// Denied commands / bypass attempts.
	denied := []struct {
		name string
		args string
		mode config.ApprovalMode
	}{
		{"read_only mode denied", `{"command":"gh auth status","secrets":["PIPE_TOK"]}`, config.ModeReadOnly},
		{"eval bypass", `{"command":"eval gh","secrets":["ENV_TOK"]}`, config.ModeSandboxAuto},
		{"set -x bypass", `{"command":"gh --help; set -x","secrets":["ENV_TOK"]}`, config.ModeSandboxAuto},
		{"set -o xtrace bypass", `{"command":"set -o xtrace","secrets":["ENV_TOK"]}`, config.ModeSandboxAuto},
		{"sh -c interpreter", `{"command":"sh -c 'gh auth status'","secrets":["PIPE_TOK"]}`, config.ModeSandboxAuto},
		{"python3 interpreter", `{"command":"python3 -c 'print(1)'","secrets":["ENV_TOK"]}`, config.ModeSandboxAuto},
		{"python3.12 interpreter", `{"command":"python3.12 -c 'print(1)'","secrets":["ENV_TOK"]}`, config.ModeSandboxAuto},
		{"node interpreter", `{"command":"node -e 'console.log(1)'","secrets":["ENV_TOK"]}`, config.ModeSandboxAuto},
		{"jq interpreter", `{"command":"jq .","secrets":["ENV_TOK"]}`, config.ModeSandboxAuto},
		{"git -c override", `{"command":"git -c core.sshCommand=id status","secrets":["ENV_TOK"]}`, config.ModeSandboxAuto},
		{"go test", `{"command":"go test ./...","secrets":["ENV_TOK"]}`, config.ModeSandboxAuto},
		{"ln symlink fd", `{"command":"ln -s /dev/fd/3 out","secrets":["PIPE_TOK"]}`, config.ModeSandboxAuto},
		{"direct secret expansion", `{"command":"gh pr list --repo $ENV_TOK","secrets":["ENV_TOK"]}`, config.ModeSandboxAuto},
		{"indirect expansion", `{"command":"gh pr list --repo ${!foo}","secrets":["ENV_TOK"]}`, config.ModeSandboxAuto},
		{"pipe_fd compound in ask mode", `{"command":"gh auth status && gh api user","secrets":["PIPE_TOK"]}`, config.ModeAsk},
		{"http secret rejected", `{"command":"curl https://api.github.com","secrets":["GH_TOKEN"]}`, config.ModeSandboxAuto},
		{"unlisted binary", `{"command":"curl https://example.com","secrets":["ENV_TOK"]}`, config.ModeSandboxAuto},
	}

	for _, tc := range denied {
		res, err := ev.Evaluate(ctx, EvalRequest{
			Mode:        tc.mode,
			ToolName:    "run_shell_with_secrets",
			Mutating:    true,
			ArgsJSON:    tc.args,
			SecretsMeta: meta,
		})
		if err != nil {
			t.Fatalf("%s: unexpected err: %v", tc.name, err)
		}
		if res.Decision != DecisionDeny {
			t.Errorf("%s: got %v (%q), want DENY", tc.name, res.Decision, res.Reason)
		}
	}

	// Unattended pipe_fd with promoted grant succeeds even when guard sidecar is degraded.
	okRes, err := ev.Evaluate(ctx, EvalRequest{
		Mode:              config.ModeSandboxAuto,
		Unattended:        true,
		ToolName:          "run_shell_with_secrets",
		Mutating:          true,
		ArgsJSON:          `{"command":"gh auth login --with-token","secrets":["PIPE_TOK"]}`,
		SecretsMeta:       meta,
		BoundSecrets:      []string{"PIPE_TOK"},
		SessionAllowRules: []string{"secret:PIPE_TOK:pipe:gh"},
	})
	if err != nil {
		t.Fatalf("unattended pipe_fd err: %v", err)
	}
	if okRes.Decision != DecisionAllow || okRes.AllowHostExec {
		t.Fatalf("unattended pipe_fd: got decision=%v allowHost=%v reason=%q", okRes.Decision, okRes.AllowHostExec, okRes.Reason)
	}

	// Unattended env denied by default when Locked.AllowUnattendedEnvSecrets == false.
	envDenied, err := ev.Evaluate(ctx, EvalRequest{
		Mode:              config.ModeSandboxAuto,
		Unattended:        true,
		ToolName:          "run_shell_with_secrets",
		Mutating:          true,
		ArgsJSON:          `{"command":"gh api user","secrets":["ENV_TOK"]}`,
		SecretsMeta:       meta,
		BoundSecrets:      []string{"ENV_TOK"},
		SessionAllowRules: []string{"secret:ENV_TOK:bin:gh"},
	})
	if err != nil {
		t.Fatalf("unattended env err: %v", err)
	}
	if envDenied.Decision != DecisionDeny || envDenied.ErrorCode != ErrCodeUnattendedSecretDenied {
		t.Fatalf("unattended env should be denied by default: got %v %q %q", envDenied.Decision, envDenied.ErrorCode, envDenied.Reason)
	}

	// Unattended env allowed when Locked.AllowUnattendedEnvSecrets == true.
	evEnvAllowed := newSecretTestEvaluator(t, true, degradedGuard)
	envOK, err := evEnvAllowed.Evaluate(ctx, EvalRequest{
		Mode:              config.ModeSandboxAuto,
		Unattended:        true,
		ToolName:          "run_shell_with_secrets",
		Mutating:          true,
		ArgsJSON:          `{"command":"gh api user","secrets":["ENV_TOK"]}`,
		SecretsMeta:       meta,
		BoundSecrets:      []string{"ENV_TOK"},
		SessionAllowRules: []string{"secret:ENV_TOK:bin:gh"},
	})
	if err != nil {
		t.Fatalf("unattended env allowed err: %v", err)
	}
	if envOK.Decision != DecisionAllow {
		t.Fatalf("unattended env with lock true: got %v %q", envOK.Decision, envOK.Reason)
	}
}

func TestSanitizeHarvestedSecretPatterns(t *testing.T) {
	t.Parallel()
	bad := []struct{ pat, tool string }{
		{"use_secret", "use_secret"},
		{"secret:*", "vault_http"},
		{"secret:GH_TOKEN:http:*:GET:/", "vault_http"},
		{"secret:GH_TOKEN:http:api.github.com:GET:/a?", "vault_http"},
		{"secret:GH_TOKEN:http:api.github.com:GET:", "vault_http"},
		{"secret:badname:http:api.github.com:GET:/", "vault_http"},
		{"secret:PATH:pipe:gh", "run_shell_with_secrets"},
		{"secret:PIPE_TOK:pipe:python3", "run_shell_with_secrets"},
		{"secret:PIPE_TOK:pipe:sh", "run_shell_with_secrets"},
		{"secret:PIPE_TOK:pipe:jq", "run_shell_with_secrets"},
		{"secret:ENV_TOK:bin:go", "run_shell_with_secrets"},
		{"secret:ENV_TOK:bin:env", "run_shell_with_secrets"},
	}
	for _, tc := range bad {
		if _, _, ok := SanitizeHarvestedPattern(tc.pat, tc.tool); ok {
			t.Errorf("expected pattern %q to be rejected", tc.pat)
		}
	}

	good := []string{
		"secret:GH_TOKEN:http:api.github.com:GET:/repos/org/",
		"secret:PIPE_TOK:pipe:gh",
		"secret:ENV_TOK:bin:gh",
	}
	for _, p := range good {
		clean, blast, ok := SanitizeHarvestedPattern(p, "vault_http")
		if !ok || clean != p || blast == "" {
			t.Errorf("expected pattern %q accepted, got clean=%q blast=%q ok=%v", p, clean, blast, ok)
		}
	}
}
