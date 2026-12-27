package config

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const settingsFilename = "settings.json"

// Option configures a Manager during construction.
type Option func(*Manager) error

// WithClock overrides the clock used for UpdatedAt timestamps (for deterministic tests).
func WithClock(fn func() time.Time) Option {
	return func(m *Manager) error {
		if fn == nil {
			return fmt.Errorf("%w: clock function must not be nil", ErrInvalidSetting)
		}
		m.now = fn
		return nil
	}
}

// Manager provides concurrency-safe access and atomic 0o600 persistence for settings.json.
type Manager struct {
	mu           sync.RWMutex
	dataDir      string
	settingsPath string
	current      Settings
	lastModTime  time.Time
	lastSize     int64
	now          func() time.Time
}

// NewManager opens or initializes settings.json under dataDir with 0o700/0o600 permissions.
func NewManager(dataDir string, opts ...Option) (*Manager, error) {
	if dataDir == "" {
		return nil, fmt.Errorf("%w: dataDir must not be empty", ErrInvalidSetting)
	}
	cleanDir := filepath.Clean(dataDir)
	if err := os.MkdirAll(cleanDir, 0o700); err != nil {
		return nil, fmt.Errorf("config: create data dir: %w", err)
	}
	//nolint:gosec // G302: private data directory requires owner execute bit (0o700).
	if err := os.Chmod(cleanDir, 0o700); err != nil {
		return nil, fmt.Errorf("config: chmod data dir: %w", err)
	}

	m := &Manager{
		dataDir:      cleanDir,
		settingsPath: filepath.Join(cleanDir, settingsFilename),
		now:          func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if err := opt(m); err != nil {
			return nil, err
		}
	}

	loaded, err := m.loadOrInit()
	if err != nil {
		return nil, err
	}
	m.current = loaded
	m.recordDiskStatLocked()
	return m, nil
}

// Get returns a defensive deep copy of the current Settings snapshot,
// automatically reloading if settings.json changed on disk.
func (m *Manager) Get() Settings {
	m.mu.RLock()
	info, err := os.Stat(m.settingsPath)
	if err != nil || (info.ModTime().Equal(m.lastModTime) && info.Size() == m.lastSize) {
		snap := cloneSettings(m.current)
		m.mu.RUnlock()
		return snap
	}
	m.mu.RUnlock()

	m.mu.Lock()
	defer m.mu.Unlock()
	if info2, err2 := os.Stat(m.settingsPath); err2 == nil && (!info2.ModTime().Equal(m.lastModTime) || info2.Size() != m.lastSize) {
		if loaded, readErr := m.readFromDisk(); readErr == nil {
			m.current = loaded
			m.lastModTime = info2.ModTime()
			m.lastSize = info2.Size()
		}
	}
	return cloneSettings(m.current)
}

func (m *Manager) recordDiskStatLocked() {
	if info, err := os.Stat(m.settingsPath); err == nil {
		m.lastModTime = info.ModTime()
		m.lastSize = info.Size()
	}
}

// Path returns the filesystem path to settings.json.
func (m *Manager) Path() string {
	return m.settingsPath
}

// Reload re-reads settings.json from disk and updates the in-memory snapshot.
func (m *Manager) Reload() (Settings, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	loaded, err := m.readFromDisk()
	if err != nil {
		return Settings{}, err
	}
	m.current = loaded
	m.recordDiskStatLocked()
	return cloneSettings(m.current), nil
}

// PatchErgonomic merges partial ergonomic updates while re-reading locked settings from disk
// so manual disk edits to locked policy keys are never overwritten.
func (m *Manager) PatchErgonomic(ctx context.Context, patch SettingsPatch) (Settings, error) {
	if err := ctx.Err(); err != nil {
		return Settings{}, err
	}
	if patch.DefaultApprovalMode != nil && *patch.DefaultApprovalMode == ModeAuto {
		return Settings{}, fmt.Errorf("%w: default_approval_mode=auto requires disk opt-in", ErrLockedSetting)
	}
	// default_approval_mode=full-access is gated by ValidateErgonomic against the
	// patch-merged locked keys below (disk opt-in, possibly unlocked by the same patch).

	m.mu.Lock()
	defer m.mu.Unlock()

	base := m.current
	if disk, err := m.readFromDisk(); err == nil {
		base.Locked = disk.Locked
	} else if !errors.Is(err, os.ErrNotExist) {
		return Settings{}, err
	}

	merged := applyErgonomicPatch(base.Ergonomic, patch)

	// Apply locked-key overrides from the patch before validating, so an atomic
	// {"allow_full_access":true,"default_approval_mode":"full-access"} patch sees
	// the unlocked key.
	next := cloneSettings(base)
	next.Ergonomic = merged
	if patch.AllowFullAccess != nil {
		next.Locked.AllowFullAccess = *patch.AllowFullAccess
	}

	if err := ValidateErgonomic(merged, next.Locked); err != nil {
		return Settings{}, err
	}
	if err := ValidateLocked(next.Locked); err != nil {
		return Settings{}, err
	}

	next.UpdatedAt = m.now().UTC()
	if err := m.writeAtomic(next); err != nil {
		return Settings{}, err
	}
	m.current = next
	m.recordDiskStatLocked()
	return cloneSettings(m.current), nil
}

func applyErgonomicPatch(base ErgonomicSettings, patch SettingsPatch) ErgonomicSettings {
	merged := applyErgonomicCorePatch(base, patch)
	merged = applyErgonomicModelPatch(merged, patch)
	return applyErgonomicUIAndEnvPatch(merged, patch)
}

func applyErgonomicCorePatch(merged ErgonomicSettings, patch SettingsPatch) ErgonomicSettings {
	if patch.DefaultApprovalMode != nil {
		merged.DefaultApprovalMode = *patch.DefaultApprovalMode
	}
	if patch.AskAutoAllowReadOnly != nil {
		merged.AskAutoAllowReadOnly = *patch.AskAutoAllowReadOnly
	}
	if patch.MaxStepsPerTurn != nil {
		merged.MaxStepsPerTurn = *patch.MaxStepsPerTurn
	}
	if patch.MaxConsecutiveToolErrors != nil {
		merged.MaxConsecutiveToolErrors = *patch.MaxConsecutiveToolErrors
	}
	if patch.CompactionThresholdRatio != nil {
		merged.CompactionThresholdRatio = *patch.CompactionThresholdRatio
	}
	if patch.ToolTimeoutSeconds != nil {
		merged.ToolTimeoutSeconds = *patch.ToolTimeoutSeconds
	}
	if patch.ScratchTTLDays != nil {
		merged.ScratchTTLDays = *patch.ScratchTTLDays
	}
	if patch.MaxConcurrentAutomations != nil {
		merged.MaxConcurrentAutomations = *patch.MaxConcurrentAutomations
	}
	return merged
}

func applyErgonomicModelPatch(merged ErgonomicSettings, patch SettingsPatch) ErgonomicSettings {
	if patch.DefaultSystemPrompt != nil {
		merged.DefaultSystemPrompt = *patch.DefaultSystemPrompt
	}
	if patch.DefaultReasoningEffort != nil {
		merged.DefaultReasoningEffort = *patch.DefaultReasoningEffort
	}
	if patch.DefaultTemperature.Set {
		if patch.DefaultTemperature.Value == nil {
			merged.DefaultTemperature = nil
		} else {
			v := *patch.DefaultTemperature.Value
			merged.DefaultTemperature = &v
		}
	}
	if patch.DefaultWebTools != nil {
		merged.DefaultWebTools = *patch.DefaultWebTools
	}
	if patch.WebSearchProvider != nil {
		merged.WebSearchProvider = strings.ToLower(strings.TrimSpace(*patch.WebSearchProvider))
	}
	return merged
}

func applyErgonomicUIAndEnvPatch(merged ErgonomicSettings, patch SettingsPatch) ErgonomicSettings {
	if patch.InterfaceLayout != nil {
		merged.InterfaceLayout = strings.ToLower(strings.TrimSpace(*patch.InterfaceLayout))
	}
	if patch.DefaultQueueMode != nil {
		merged.DefaultQueueMode = strings.ToLower(strings.TrimSpace(*patch.DefaultQueueMode))
	}
	if patch.ComposerSendKey != nil {
		merged.ComposerSendKey = strings.ToLower(strings.TrimSpace(*patch.ComposerSendKey))
	}
	if patch.SandboxEnabled != nil {
		merged.SandboxEnabled = *patch.SandboxEnabled
	}
	if len(patch.ShellEnvVarsSet) > 0 || len(patch.ShellEnvVarsDelete) > 0 {
		nextEnv := make(map[string]string, len(merged.ShellEnvVars)+len(patch.ShellEnvVarsSet))
		maps.Copy(nextEnv, merged.ShellEnvVars)
		for _, k := range patch.ShellEnvVarsDelete {
			delete(nextEnv, strings.TrimSpace(k))
		}
		for k, v := range patch.ShellEnvVarsSet {
			nextEnv[strings.TrimSpace(k)] = v
		}
		merged.ShellEnvVars = nextEnv
	}
	return merged
}

func (m *Manager) loadOrInit() (Settings, error) {
	loaded, err := m.readFromDisk()
	if err == nil {
		return loaded, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return Settings{}, err
	}

	def := DefaultSettings(m.settingsPath)
	def.UpdatedAt = m.now().UTC()
	if err := m.writeAtomic(def); err != nil {
		return Settings{}, err
	}
	return def, nil
}

func (m *Manager) readFromDisk() (Settings, error) {
	info, err := os.Stat(m.settingsPath)
	if err != nil {
		return Settings{}, err
	}
	raw, err := os.ReadFile(m.settingsPath)
	if err != nil {
		return Settings{}, fmt.Errorf("config: read settings: %w", err)
	}

	def := DefaultSettings(m.settingsPath)
	disk := diskSettings{
		Version:   def.Version,
		Ergonomic: def.Ergonomic,
		Locked:    def.Locked,
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&disk); err != nil {
		return Settings{}, fmt.Errorf("%w: parse settings.json: %w", ErrInvalidSetting, err)
	}
	if err := ensureEOF(dec); err != nil {
		return Settings{}, fmt.Errorf("%w: parse settings.json: %w", ErrInvalidSetting, err)
	}
	if disk.Version != CurrentSettingsVersion {
		return Settings{}, fmt.Errorf("%w: unsupported settings version %d", ErrInvalidSetting, disk.Version)
	}
	if disk.Ergonomic.InterfaceLayout == "" {
		disk.Ergonomic.InterfaceLayout = DefaultInterfaceLayout
	}
	if disk.Ergonomic.DefaultQueueMode == "" {
		disk.Ergonomic.DefaultQueueMode = DefaultQueueMode
	}
	if disk.Ergonomic.ComposerSendKey == "" {
		disk.Ergonomic.ComposerSendKey = DefaultComposerSendKey
	}
	if disk.Ergonomic.ShellEnvVars == nil {
		disk.Ergonomic.ShellEnvVars = map[string]string{}
	}
	if disk.Ergonomic.MaxConcurrentAutomations == 0 {
		disk.Ergonomic.MaxConcurrentAutomations = DefaultMaxConcurrentAutomations
	}
	if err := ValidateLocked(disk.Locked); err != nil {
		return Settings{}, err
	}
	if err := ValidateErgonomic(disk.Ergonomic, disk.Locked); err != nil {
		return Settings{}, err
	}

	s := Settings{
		Version:      disk.Version,
		Ergonomic:    disk.Ergonomic,
		Locked:       disk.Locked,
		LockedKeys:   LockedKeys(),
		SettingsPath: m.settingsPath,
		UpdatedAt:    info.ModTime().UTC(),
	}
	return cloneSettings(s), nil
}

func (m *Manager) writeAtomic(s Settings) error {
	payload := diskSettings{
		Version:   s.Version,
		Ergonomic: s.Ergonomic,
		Locked:    s.Locked,
	}
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("config: marshal settings: %w", err)
	}
	encoded = append(encoded, '\n')

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return fmt.Errorf("config: random suffix: %w", err)
	}
	tmpPath := fmt.Sprintf("%s.tmp.%s", m.settingsPath, hex.EncodeToString(rnd[:]))

	//nolint:gosec // G304: tmpPath is derived from canonical dataDir with CSPRNG suffix.
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("config: open temp settings: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := f.Write(encoded); err != nil {
		_ = f.Close()
		return fmt.Errorf("config: write temp settings: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("config: sync temp settings: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("config: close temp settings: %w", err)
	}
	if err := os.Rename(tmpPath, m.settingsPath); err != nil {
		return fmt.Errorf("config: rename settings: %w", err)
	}
	cleanup = false

	dirFD, err := os.Open(m.dataDir)
	if err == nil {
		_ = dirFD.Sync()
		_ = dirFD.Close()
	}
	return nil
}
