package automation

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/vault"
)

func normalizeSecretBindings(names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if err := vault.ValidateSecretName(name); err != nil {
			return nil, fmt.Errorf("%w: invalid secret binding %q: %w", ErrInvalidAutomation, name, err)
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	slices.Sort(out)
	return out, nil
}

func marshalSecretBindings(names []string) string {
	norm, err := normalizeSecretBindings(names)
	if err != nil || len(norm) == 0 {
		return "[]"
	}
	raw, err := json.Marshal(norm)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func parseBoundSecretsJSON(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil
	}
	return out
}

func (m *Manager) validateSecretBindingsPolicy(ctx context.Context, names []string, allowUnscreenedWebhook, forEnable bool) error {
	norm, err := normalizeSecretBindings(names)
	if err != nil {
		return err
	}
	if len(norm) == 0 {
		return nil
	}
	if allowUnscreenedWebhook {
		return fmt.Errorf("%w: allow_unscreened_webhook cannot be enabled when secret_bindings are configured", ErrInvalidAutomation)
	}
	if m.vault == nil {
		return nil
	}
	allowUnattendedEnv := m.settings.Get().Locked.AllowUnattendedEnvSecrets
	for _, name := range norm {
		meta, err := m.vault.GetMetadataByName(ctx, name)
		if err != nil {
			return fmt.Errorf("%w: bound secret %q not found in shared vault", ErrInvalidAutomation, name)
		}
		if meta.Scope == "session" {
			return fmt.Errorf("%w: session-scoped secret %q cannot be bound to automations", ErrInvalidAutomation, name)
		}
		if forEnable && meta.ExposureMode == vault.ExposureEnv && !allowUnattendedEnv {
			return fmt.Errorf("%w: env secret %q requires locked.allow_unattended_env_secrets=true for unattended automations", ErrInvalidAutomation, name)
		}
	}
	return nil
}

func isSecretGrantCandidate(toolName, pattern string) bool {
	switch toolName {
	case "vault_http", "vault_totp", "run_shell_with_secrets", "use_secret":
		return true
	}
	return strings.HasPrefix(strings.TrimSpace(pattern), "secret:")
}

func (m *Manager) validatePatchSecretPolicy(ctx context.Context, id string, patch *store.AutomationPatch) error {
	if patch.SecretBindingsJSON == nil && patch.AllowUnscreenedWebhook == nil {
		return nil
	}
	curr, err := m.store.GetAutomation(ctx, id)
	if err != nil {
		return err
	}
	bindingsRaw := curr.SecretBindingsJSON
	if patch.SecretBindingsJSON != nil {
		norm := parseBoundSecretsJSON(*patch.SecretBindingsJSON)
		reencoded := marshalSecretBindings(norm)
		if _, err := normalizeSecretBindings(norm); err != nil {
			return err
		}
		patch.SecretBindingsJSON = &reencoded
		bindingsRaw = reencoded
	}
	allowUnscreened := curr.AllowUnscreenedWebhook
	if patch.AllowUnscreenedWebhook != nil {
		allowUnscreened = *patch.AllowUnscreenedWebhook
	}
	return m.validateSecretBindingsPolicy(ctx, parseBoundSecretsJSON(bindingsRaw), allowUnscreened, false)
}
