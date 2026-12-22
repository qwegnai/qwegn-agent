package tools

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/vault"
)

type captureRunner struct {
	lastReq sandbox.ShellRequest
	res     sandbox.ShellResult
	err     error
}

func (c *captureRunner) RenderProfile(_ sandbox.ProfileOptions) (string, error) {
	return "", nil
}

func (c *captureRunner) SmokeTest(_ context.Context, _ string) error {
	return nil
}

func (c *captureRunner) RunShell(_ context.Context, req sandbox.ShellRequest) (sandbox.ShellResult, error) {
	c.lastReq = req
	c.lastReq.EnvVars = maps.Clone(req.EnvVars)
	// Close ExtraFiles like SeatbeltRunner does.
	for _, f := range req.ExtraFiles {
		if f != nil {
			_ = f.Close()
		}
	}
	return c.res, c.err
}

func TestFrozenEightToolPrefixUnchanged(t *testing.T) {
	t.Parallel()
	reg, err := NewRegistry(RegistryDeps{})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	frozen := reg.FrozenDefinitions()
	wantNames := []string{
		"read_file", "search_files", "edit_file", "run_shell",
		"qwg_vault_query", "qwg_vault_status", "qwg_vault_mount", "qwg_episodic_recover",
	}
	if len(frozen) != len(wantNames) {
		t.Fatalf("got %d frozen tools, want %d", len(frozen), len(wantNames))
	}
	for i, want := range wantNames {
		if frozen[i].Function.Name != want {
			t.Errorf("frozen[%d] = %q, want %q", i, frozen[i].Function.Name, want)
		}
	}
	runShellSchema := string(frozen[3].Function.Parameters)
	if !strings.Contains(runShellSchema, `"additionalProperties":false`) {
		t.Fatalf("run_shell schema lost additionalProperties:false: %s", runShellSchema)
	}
	if strings.Contains(runShellSchema, `"secrets"`) {
		t.Fatalf("run_shell schema must not include secrets property: %s", runShellSchema)
	}
	// Verify the 4 post-prefix Vault tools exist in the registry without entering FrozenDefinitions.
	for _, name := range []string{"vault_list_secrets", "request_secret", "vault_http", "run_shell_with_secrets"} {
		if _, ok := reg.Get(name); !ok {
			t.Errorf("expected post-prefix tool %q registered", name)
		}
	}
}

func TestRunShellWithSecretsPipeFDAndEnvRedaction(t *testing.T) {
	t.Parallel()
	const pipeSecret = "pipe_secret_alpha_123456"
	const envSecret = "env_secret_beta_654321"

	tmp := t.TempDir()
	jail, err := sandbox.OpenWorkspaceJail(tmp, t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatalf("NewWorkspaceJail: %v", err)
	}
	t.Cleanup(func() { _ = jail.Close() })

	sv := &fakeSecretVault{
		metas: map[string]vault.SecretMetadata{
			"PIPE_TOK": {Name: "PIPE_TOK", ExposureMode: vault.ExposurePipeFD, AllowedBins: []string{"gh"}},
			"ENV_TOK":  {Name: "ENV_TOK", ExposureMode: vault.ExposureEnv, AllowedBins: []string{"gh"}},
		},
		values: map[string][]byte{
			"PIPE_TOK": []byte(pipeSecret),
			"ENV_TOK":  []byte(envSecret),
		},
	}

	runner := &captureRunner{
		res: sandbox.ShellResult{
			Stdout:   []byte("ok " + pipeSecret + "\n"),
			Stderr:   []byte("err " + envSecret + "\n"),
			ExitCode: 0,
		},
	}
	reg, err := NewRegistry(RegistryDeps{Vault: sv, Runner: runner})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	redactor := vault.NewSessionRedactor()
	t.Cleanup(redactor.Clear)
	var liveOut strings.Builder
	env := ExecEnv{
		SessionID: "sess-1",
		Jail:      jail,
		Redactor:  redactor,
		OnOutput: func(_ string, chunk []byte) {
			liveOut.Write(chunk)
		},
	}

	rawArgs, _ := json.Marshal(map[string]any{
		"command": "gh auth login --with-token",
		"secrets": []string{"PIPE_TOK", "ENV_TOK"},
	})
	out, err := reg.Execute(context.Background(), env, "run_shell_with_secrets", rawArgs)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(runner.lastReq.DirectExec) != 4 || runner.lastReq.DirectExec[0] != "gh" {
		t.Fatalf("expected DirectExec [gh auth login --with-token], got %v", runner.lastReq.DirectExec)
	}
	if runner.lastReq.HostExec || runner.lastReq.FullAccessEnv {
		t.Fatal("run_shell_with_secrets must always force Seatbelt (!HostExec)")
	}
	if runner.lastReq.EnvVars["QWG_SECRET_FD_PIPE_TOK"] != "/dev/fd/3" {
		t.Fatalf("expected QWG_SECRET_FD_PIPE_TOK=/dev/fd/3, got %q", runner.lastReq.EnvVars["QWG_SECRET_FD_PIPE_TOK"])
	}
	if _, leakedPipe := runner.lastReq.EnvVars["PIPE_TOK"]; leakedPipe {
		t.Fatal("pipe_fd secret must never be placed in EnvVars")
	}
	if runner.lastReq.EnvVars["ENV_TOK"] != envSecret {
		t.Fatal("env secret was not injected into EnvVars")
	}
	if strings.Contains(out.OutputInline, pipeSecret) || strings.Contains(out.OutputInline, envSecret) {
		t.Fatalf("leaked secret in budgeted output: %q", out.OutputInline)
	}
}
