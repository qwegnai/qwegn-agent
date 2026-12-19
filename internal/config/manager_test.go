package config

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestManager_InitPatchAndPreserveDiskLockedEdits(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "agent-data")
	fixedNow := time.Date(2026, 12, 16, 22, 0, 0, 0, time.UTC)

	mgr, err := NewManager(dir, WithClock(func() time.Time { return fixedNow }))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// Verify 0o700 dir and 0o600 settings.json permissions.
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Errorf("dir perm = %o, want 0700", perm)
	}
	fileInfo, err := os.Stat(mgr.Path())
	if err != nil {
		t.Fatalf("stat settings.json: %v", err)
	}
	if perm := fileInfo.Mode().Perm(); perm != 0o600 {
		t.Errorf("settings.json perm = %o, want 0600", perm)
	}

	// Mutating returned snapshot must not affect Manager internals.
	snap := mgr.Get()
	snap.Locked.ToolRules.Allow[0] = "mutated"
	if mgr.Get().Locked.ToolRules.Allow[0] == "mutated" {
		t.Fatalf("Get() returned aliased slice")
	}

	// Simulate manual operator disk edit to a locked key (shell_env_allowlist).
	raw, err := os.ReadFile(mgr.Path())
	if err != nil {
		t.Fatalf("read settings.json: %v", err)
	}
	var onDisk map[string]any
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	lockedMap, ok := onDisk["locked"].(map[string]any)
	if !ok {
		t.Fatalf("locked field missing or non-object")
	}
	lockedMap["shell_env_allowlist"] = []string{"GOPRIVATE"}
	updatedRaw, err := json.MarshalIndent(onDisk, "", "  ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(mgr.Path(), updatedRaw, 0o600); err != nil {
		t.Fatalf("write manual edit: %v", err)
	}

	// Patch ergonomic setting (including setting then clearing default_temperature).
	temp := 0.35
	steps := 40
	patched, err := mgr.PatchErgonomic(t.Context(), SettingsPatch{
		MaxStepsPerTurn:    &steps,
		DefaultTemperature: Optional[float64]{Set: true, Value: &temp},
	})
	if err != nil {
		t.Fatalf("PatchErgonomic: %v", err)
	}
	if patched.Ergonomic.MaxStepsPerTurn != 40 {
		t.Errorf("MaxStepsPerTurn = %d, want 40", patched.Ergonomic.MaxStepsPerTurn)
	}
	if patched.Ergonomic.DefaultTemperature == nil || *patched.Ergonomic.DefaultTemperature != 0.35 {
		t.Errorf("DefaultTemperature = %v, want 0.35", patched.Ergonomic.DefaultTemperature)
	}
	if len(patched.Locked.ShellEnvAllowlist) != 1 || patched.Locked.ShellEnvAllowlist[0] != "GOPRIVATE" {
		t.Errorf("manual disk edit to locked key was lost: %+v", patched.Locked.ShellEnvAllowlist)
	}

	// Clear default_temperature back to null via explicit tri-state null.
	cleared, err := mgr.PatchErgonomic(t.Context(), SettingsPatch{
		DefaultTemperature: Optional[float64]{Set: true, Value: nil},
	})
	if err != nil {
		t.Fatalf("PatchErgonomic clear temp: %v", err)
	}
	if cleared.Ergonomic.DefaultTemperature != nil {
		t.Errorf("expected nil temperature after explicit null patch, got %v", *cleared.Ergonomic.DefaultTemperature)
	}

	// Attempting auto mode via PatchErgonomic fails closed.
	autoMode := ModeAuto
	if _, err := mgr.PatchErgonomic(t.Context(), SettingsPatch{DefaultApprovalMode: &autoMode}); !errors.Is(err, ErrLockedSetting) {
		t.Errorf("PatchErgonomic(auto) err = %v, want ErrLockedSetting", err)
	}

	// Attempting full-access mode via PatchErgonomic also fails closed (disk opt-in only).
	fullAccessMode := ModeFullAccess
	if _, err := mgr.PatchErgonomic(t.Context(), SettingsPatch{DefaultApprovalMode: &fullAccessMode}); !errors.Is(err, ErrLockedSetting) {
		t.Errorf("PatchErgonomic(full-access) err = %v, want ErrLockedSetting", err)
	}

	// Cancelled context returns context.Canceled.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := mgr.PatchErgonomic(ctx, SettingsPatch{}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled PatchErgonomic err = %v, want context.Canceled", err)
	}
}

func TestManager_PatchAllowFullAccessToggle(t *testing.T) {
	t.Parallel()

	mgr, err := NewManager(filepath.Join(t.TempDir(), "agent-data"))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if mgr.Get().Locked.AllowFullAccess {
		t.Fatalf("allow_full_access must default to false")
	}

	// Toggling the key via patch persists to disk and returns the updated snapshot.
	unlocked := true
	patched, err := mgr.PatchErgonomic(t.Context(), SettingsPatch{AllowFullAccess: &unlocked})
	if err != nil {
		t.Fatalf("PatchErgonomic(allow_full_access=true): %v", err)
	}
	if !patched.Locked.AllowFullAccess {
		t.Fatalf("expected Locked.AllowFullAccess=true, got %+v", patched.Locked)
	}
	raw, err := os.ReadFile(mgr.Path())
	if err != nil {
		t.Fatalf("read settings.json: %v", err)
	}
	var onDisk map[string]any
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	lockedMap, _ := onDisk["locked"].(map[string]any)
	if lockedMap["allow_full_access"] != true {
		t.Fatalf("allow_full_access not persisted to disk: %+v", onDisk["locked"])
	}

	// With the key unlocked, the full-access default mode is accepted.
	fullAccess := ModeFullAccess
	patched, err = mgr.PatchErgonomic(t.Context(), SettingsPatch{DefaultApprovalMode: &fullAccess})
	if err != nil {
		t.Fatalf("PatchErgonomic(full-access after unlock): %v", err)
	}
	if patched.Ergonomic.DefaultApprovalMode != ModeFullAccess {
		t.Fatalf("expected full-access default, got %q", patched.Ergonomic.DefaultApprovalMode)
	}

	// An atomic unlock+full-access patch on a fresh manager also succeeds.
	mgr2, err := NewManager(filepath.Join(t.TempDir(), "agent-data2"))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if _, err := mgr2.PatchErgonomic(t.Context(), SettingsPatch{AllowFullAccess: &unlocked, DefaultApprovalMode: &fullAccess}); err != nil {
		t.Fatalf("atomic allow_full_access+full-access patch: %v", err)
	}

	// Re-locking a fresh manager (default mode untouched) persists false again.
	mgr3, err := NewManager(filepath.Join(t.TempDir(), "agent-data3"))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if _, err := mgr3.PatchErgonomic(t.Context(), SettingsPatch{AllowFullAccess: &unlocked}); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	locked := false
	relocked, err := mgr3.PatchErgonomic(t.Context(), SettingsPatch{AllowFullAccess: &locked})
	if err != nil {
		t.Fatalf("re-lock: %v", err)
	}
	if relocked.Locked.AllowFullAccess {
		t.Fatalf("expected AllowFullAccess=false after re-lock")
	}
}

func TestManager_PatchUnrelatedErgonomicFieldWhileDiskAutoModeActive(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "agent-auto")
	settingsPath := filepath.Join(dir, "settings.json")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	def := DefaultSettings(settingsPath)
	def.Ergonomic.DefaultApprovalMode = ModeAuto
	def.Locked.AllowAutoMode = true
	raw, err := json.MarshalIndent(diskSettings{
		Version:   def.Version,
		Ergonomic: def.Ergonomic,
		Locked:    def.Locked,
	}, "", "  ")
	if err != nil {
		t.Fatalf("MarshalIndent: %v", err)
	}
	if err := os.WriteFile(settingsPath, raw, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	mgr, err := NewManager(dir)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if mgr.Get().Ergonomic.DefaultApprovalMode != ModeAuto {
		t.Fatalf("expected disk ModeAuto active, got %q", mgr.Get().Ergonomic.DefaultApprovalMode)
	}

	// Patching an unrelated ergonomic field must succeed and preserve disk-opted auto mode.
	timeout := 90
	patched, err := mgr.PatchErgonomic(t.Context(), SettingsPatch{ToolTimeoutSeconds: &timeout})
	if err != nil {
		t.Fatalf("PatchErgonomic(tool_timeout_seconds) failed while auto active: %v", err)
	}
	if patched.Ergonomic.ToolTimeoutSeconds != 90 || patched.Ergonomic.DefaultApprovalMode != ModeAuto {
		t.Fatalf("unexpected patched settings: %+v", patched.Ergonomic)
	}

	// Directly requesting ModeAuto via PATCH must still fail with ErrLockedSetting.
	autoMode := ModeAuto
	if _, err := mgr.PatchErgonomic(t.Context(), SettingsPatch{DefaultApprovalMode: &autoMode}); !errors.Is(err, ErrLockedSetting) {
		t.Fatalf("PatchErgonomic(default_approval_mode=auto) err = %v, want ErrLockedSetting", err)
	}
}

func TestGetAutoReloadsOnExternalDiskEdit(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	mgr, err := NewManager(dir)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if got := mgr.Get().Ergonomic.ToolTimeoutSeconds; got != DefaultToolTimeoutSeconds {
		t.Fatalf("initial ToolTimeoutSeconds = %d, want %d", got, DefaultToolTimeoutSeconds)
	}

	// Simulate editing ~/.qwg/agent/settings.json directly on disk with another tool/editor.
	s := mgr.Get()
	s.Ergonomic.ToolTimeoutSeconds = 300
	raw, err := json.MarshalIndent(diskSettings{
		Version:   s.Version,
		Ergonomic: s.Ergonomic,
		Locked:    s.Locked,
	}, "", "  ")
	if err != nil {
		t.Fatalf("MarshalIndent: %v", err)
	}
	if err := os.WriteFile(mgr.Path(), append(raw, '\n'), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if got := mgr.Get().Ergonomic.ToolTimeoutSeconds; got != 300 {
		t.Fatalf("expected Get() to auto-reload ToolTimeoutSeconds=300 from disk, got %d", got)
	}
}
