package store

import (
	"errors"
	"testing"
	"time"
)

func TestVaultStoreCRUDAndAutoDisable(t *testing.T) {
	t.Parallel()
	st, err := Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Create secret.
	sec, err := st.CreateVaultSecret(t.Context(), VaultSecret{
		Name:         "GITHUB_TOKEN",
		Description:  "GitHub API token",
		ExposureMode: "http",
		Scope:        "global",
		AllowedHosts: []string{"api.github.com"},
		HeaderName:   "Authorization",
		HeaderFormat: "Bearer {secret}",
		Ciphertext:   make([]byte, 64),
		Nonce:        make([]byte, 12),
		KeyVersion:   1,
	})
	if err != nil {
		t.Fatalf("CreateVaultSecret: %v", err)
	}

	// Duplicate name fails.
	if _, err := st.CreateVaultSecret(t.Context(), VaultSecret{
		Name:         "GITHUB_TOKEN",
		ExposureMode: "http",
		Scope:        "global",
		HeaderName:   "Authorization",
		HeaderFormat: "Bearer {secret}",
		Ciphertext:   make([]byte, 64),
		Nonce:        make([]byte, 12),
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate CreateVaultSecret err = %v, want ErrConflict", err)
	}

	// Invalid lowercase name rejected by SQLite CHECK.
	if _, err := st.CreateVaultSecret(t.Context(), VaultSecret{
		Name:         "github_lower",
		ExposureMode: "http",
		Scope:        "global",
		HeaderName:   "Authorization",
		HeaderFormat: "Bearer {secret}",
		Ciphertext:   make([]byte, 64),
		Nonce:        make([]byte, 12),
	}); err == nil {
		t.Fatal("expected SQLite CHECK to reject lowercase secret name")
	}

	// List clears ciphertext/nonce.
	list, err := st.ListVaultSecrets(t.Context())
	if err != nil || len(list) != 1 || list[0].Ciphertext != nil || list[0].Nonce != nil {
		t.Fatalf("unexpected ListVaultSecrets: %+v err=%v", list, err)
	}

	// Create automation binding GITHUB_TOKEN and enable it.
	auto, err := st.CreateAutomation(t.Context(), Automation{
		Name:               "PR Digest",
		WorkspacePath:      "/tmp/ws",
		TriggerType:        TriggerCron,
		TriggerConfigJSON:  `{"expr":"0 9 * * *"}`,
		Prompt:             "List PRs",
		SecretBindingsJSON: `["GITHUB_TOKEN"]`,
	}, nil)
	if err != nil {
		t.Fatalf("CreateAutomation: %v", err)
	}
	if _, err := st.UpsertAutomationGrant(t.Context(), AutomationGrant{
		AutomationID:  auto.ID,
		Pattern:       "secret:GITHUB_TOKEN:http:api.github.com:GET:/repos/*",
		ToolName:      "use_secret",
		BlastRadius:   "HTTP GET api.github.com",
		Status:        "active",
		HarvestedFrom: "user_manual",
	}); err != nil {
		t.Fatalf("UpsertAutomationGrant: %v", err)
	}
	origHash := auto.SpecSHA256
	if _, err := st.EnableAutomation(t.Context(), auto.ID, origHash, nil); err != nil {
		t.Fatalf("EnableAutomation: %v", err)
	}

	// Widening allowed_hosts with disableAutos=true disables automation, updates spec_sha256, and revokes grants.
	sec.AllowedHosts = []string{"api.github.com", "uploads.github.com"}
	sec.KeyVersion = 2
	_, affected, err := st.UpdateVaultSecret(t.Context(), sec, true, "Secret policy changed")
	if err != nil {
		t.Fatalf("UpdateVaultSecret: %v", err)
	}
	if len(affected) != 1 || affected[0] != auto.ID {
		t.Fatalf("affected = %v, want [%s]", affected, auto.ID)
	}
	reloaded, err := st.GetAutomation(t.Context(), auto.ID)
	if err != nil {
		t.Fatalf("GetAutomation: %v", err)
	}
	if reloaded.Enabled {
		t.Fatal("expected automation to be disabled after secret widening")
	}
	if reloaded.SpecSHA256 == origHash {
		t.Fatal("expected spec_sha256 to change after secret allowed_hosts changed")
	}
	grants, err := st.ListAutomationGrants(t.Context(), auto.ID)
	if err != nil || len(grants) != 0 {
		t.Fatalf("expected secret grants revoked, got %+v err=%v", grants, err)
	}

	// Audit log.
	if err := st.AppendVaultAudit(t.Context(), VaultAuditEntry{
		SecretID:   &sec.ID,
		SecretName: sec.Name,
		ActorKind:  "user",
		Action:     "create",
		Target:     "https://api.github.com/",
		Reason:     "OK",
	}); err != nil {
		t.Fatalf("AppendVaultAudit: %v", err)
	}
	audit, err := st.ListVaultAudit(t.Context(), sec.ID, 10)
	if err != nil || len(audit) != 1 || audit[0].Action != "create" {
		t.Fatalf("unexpected ListVaultAudit: %+v err=%v", audit, err)
	}

	// Delete secret.
	if _, _, err := st.DeleteVaultSecret(t.Context(), sec.ID, "Secret deleted"); err != nil {
		t.Fatalf("DeleteVaultSecret: %v", err)
	}
	if n, _ := st.CountVaultSecrets(t.Context()); n != 0 {
		t.Fatalf("expected 0 secrets after delete, got %d", n)
	}
}

func TestSecretRequestsLifecycle(t *testing.T) {
	t.Parallel()
	st, err := Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sess, err := st.CreateSession(t.Context(), Session{Title: "S1"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	msg, err := st.AppendMessage(t.Context(), Message{SessionID: sess.ID, Role: RoleAssistant}, nil)
	if err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	tr, err := st.CreateToolRun(t.Context(), ToolRun{
		ToolCallID: "tc1", SessionID: sess.ID, MessageID: msg.ID,
		Source: ToolSourceBuiltin, ToolName: "request_secret", ArgsJSON: "{}",
		GuardVerdict: "skipped", Status: ToolRunRunning,
	})
	if err != nil {
		t.Fatalf("CreateToolRun: %v", err)
	}

	req, err := st.CreateSecretRequest(t.Context(), SecretRequest{
		SessionID: sess.ID, ToolRunID: tr.ID, SecretName: "API_TOKEN",
		ExposureMode: "http", TargetHint: "api.example.com", Reason: "Need token",
		ExpiresAt: time.Now().UTC().Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateSecretRequest: %v", err)
	}

	// Second concurrent pending request in same session rejected.
	if _, err := st.CreateSecretRequest(t.Context(), SecretRequest{
		SessionID: sess.ID, ToolRunID: tr.ID, SecretName: "OTHER_TOKEN",
		ExposureMode: "http", ExpiresAt: time.Now().UTC().Add(2 * time.Minute),
	}); !errors.Is(err, ErrSecretRequestPending) {
		t.Fatalf("second pending request err = %v, want ErrSecretRequestPending", err)
	}

	// Cross-session resolve fails with ErrNotFound.
	if _, err := st.ResolveSecretRequest(t.Context(), "other-session", req.ID, SecretRequestDenied); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-session resolve err = %v, want ErrNotFound", err)
	}

	// Valid resolve succeeds.
	resolved, err := st.ResolveSecretRequest(t.Context(), sess.ID, req.ID, SecretRequestGrantedSession)
	if err != nil || resolved.Status != SecretRequestGrantedSession {
		t.Fatalf("ResolveSecretRequest: %+v err=%v", resolved, err)
	}
}
