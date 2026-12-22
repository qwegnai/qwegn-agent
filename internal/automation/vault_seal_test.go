package automation

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/vault"
)

type preflightCaptureRunner struct {
	lastEnv map[string]string
}

func (r *preflightCaptureRunner) RenderProfile(_ sandbox.ProfileOptions) (string, error) {
	return "", nil
}

func (r *preflightCaptureRunner) SmokeTest(_ context.Context, _ string) error {
	return nil
}

func (r *preflightCaptureRunner) RunShell(_ context.Context, req sandbox.ShellRequest) (sandbox.ShellResult, error) {
	r.lastEnv = req.EnvVars
	return sandbox.ShellResult{Stdout: []byte("ok\n"), ExitCode: 0}, nil
}

func newVaultSealTestManager(t *testing.T) (*Manager, *store.Store, *vault.Manager, *preflightCaptureRunner) {
	t.Helper()
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	st, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfgMgr, err := config.NewManager(dataDir)
	if err != nil {
		t.Fatalf("config.NewManager: %v", err)
	}
	kp := vault.NewKeyProvider(dataDir, vault.WithFileKeyOnly(true))
	vm, err := vault.NewManager(ctx, st, kp)
	if err != nil {
		t.Fatalf("vault.NewManager: %v", err)
	}
	t.Cleanup(func() { _ = vm.Close() })
	runner := &preflightCaptureRunner{}
	am, err := NewManager(Deps{
		Store:    st,
		Settings: cfgMgr,
		Runner:   runner,
		Vault:    vm,
		DataDir:  dataDir,
	})
	if err != nil {
		t.Fatalf("automation.NewManager: %v", err)
	}
	t.Cleanup(func() { _ = am.Shutdown(context.Background()) })
	return am, st, vm, runner
}

func TestVaultSealRulesAndTOCTOUAutoDisable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	am, st, vm, runner := newVaultSealTestManager(t)

	httpSec, err := vm.Create(ctx, vault.CreateInput{
		Name:         "GH_API_TOK",
		Value:        "ghp_secret_value_123456",
		ExposureMode: vault.ExposureHTTP,
		AllowedHosts: []string{"api.github.com"},
	}, "user", "u1")
	if err != nil {
		t.Fatalf("create http secret: %v", err)
	}
	if _, err := vm.Create(ctx, vault.CreateInput{
		Name:         "ENV_CLI_TOK",
		Value:        "env_secret_value_654321",
		ExposureMode: vault.ExposureEnv,
		AllowedBins:  []string{"gh"},
	}, "user", "u1"); err != nil {
		t.Fatalf("create env secret: %v", err)
	}

	// allow_unscreened_webhook + secret_bindings must be rejected.
	if _, err := am.Create(ctx, DraftInput{
		Name:                   "HookWithSecret",
		TriggerType:            "webhook",
		TriggerConfig:          json.RawMessage(`{"slug":"sec-hook"}`),
		Prompt:                 "run",
		AllowUnscreenedWebhook: true,
		SecretBindings:         []string{"GH_API_TOK"},
	}); !errors.Is(err, ErrInvalidAutomation) {
		t.Fatalf("expected ErrInvalidAutomation for unscreened webhook with secret, got %v", err)
	}

	// Valid automation binding GH_API_TOK.
	auto, err := am.Create(ctx, DraftInput{
		Name:            "GHCheck",
		TriggerType:     "interval",
		TriggerConfig:   json.RawMessage(`{"every":"10m"}`),
		Prompt:          "Check PRs",
		SecretBindings:  []string{"GH_API_TOK"},
		PreflightScript: "echo ok",
	})
	if err != nil {
		t.Fatalf("create automation: %v", err)
	}
	enabled, err := am.Enable(ctx, auto.ID, auto.SpecSHA256)
	if err != nil || !enabled.Enabled {
		t.Fatalf("enable automation: %v", err)
	}

	// Preflight script receives ZERO Vault secret env vars.
	run, err := st.EnqueueEventRunTx(ctx, auto.ID, "manual", nil, `{}`)
	if err != nil {
		t.Fatalf("enqueue run: %v", err)
	}
	am.stepPreflight(ctx, run, enabled)
	if _, leaked := runner.lastEnv["GH_API_TOK"]; leaked {
		t.Fatal("preflight_script must never receive Vault secrets")
	}

	// Widening allowed_hosts auto-disables automation and invalidates old spec_sha256.
	_, affected, err := vm.UpdateMeta(ctx, httpSec.ID, vault.MetaPatch{
		AllowedHosts: &[]string{"api.github.com", "uploads.github.com"},
	}, "user", "u1")
	if err != nil {
		t.Fatalf("UpdateMeta widen: %v", err)
	}
	if len(affected) != 1 || affected[0] != auto.ID {
		t.Fatalf("expected automation %s auto-disabled, got %v", auto.ID, affected)
	}
	if _, err := am.Enable(ctx, auto.ID, auto.SpecSHA256); !errors.Is(err, store.ErrAutomationSpecChanged) {
		t.Fatalf("expected ErrAutomationSpecChanged for stale spec hash, got %v", err)
	}

	// env secret automation cannot be enabled when AllowUnattendedEnvSecrets == false.
	envAuto, err := am.Create(ctx, DraftInput{
		Name:           "EnvAuto",
		TriggerType:    "interval",
		TriggerConfig:  json.RawMessage(`{"every":"10m"}`),
		Prompt:         "Run gh",
		SecretBindings: []string{"ENV_CLI_TOK"},
	})
	if err != nil {
		t.Fatalf("create env automation: %v", err)
	}
	if _, err := am.Enable(ctx, envAuto.ID, envAuto.SpecSHA256); !errors.Is(err, ErrInvalidAutomation) {
		t.Fatalf("expected ErrInvalidAutomation enabling env secret without lock opt-in, got %v", err)
	}

	// Secret grant candidates stay candidate even when approved_session.
	if !isSecretGrantCandidate("vault_http", "secret:GH_API_TOK:http:api.github.com:GET:/") {
		t.Fatal("expected vault_http secret grant to be candidate-only")
	}
	if !isSecretGrantCandidate("run_shell_with_secrets", "secret:ENV_CLI_TOK:bin:gh") {
		t.Fatal("expected run_shell_with_secrets grant to be candidate-only")
	}
	if !isSecretGrantCandidate("use_secret", "use_secret") {
		t.Fatal("expected use_secret grant to be candidate-only")
	}
}
