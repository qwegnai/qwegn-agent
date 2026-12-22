package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	// CurrentSettingsVersion is the supported on-disk settings.json schema version.
	CurrentSettingsVersion = 1

	// DefaultMaxStepsPerTurn is the default turn step cap; 0 means unbounded
	// (the agent runs until the goal is complete or tool errors repeat).
	DefaultMaxStepsPerTurn                = 0
	DefaultMaxConsecutiveToolErrors       = 3
	DefaultCompactionThresholdRatio       = 0.75
	DefaultToolTimeoutSeconds             = 60
	DefaultScratchTTLDays                 = 7
	DefaultMaxConcurrentAutomations       = 1
	MinConcurrentAutomations              = 1
	MaxAllowedConcurrentAutomations       = 8
	DefaultReasoningEffort                = "inherit"
	DefaultEngineURL                      = "http://127.0.0.1:8080"
	DefaultApprovalTTLSeconds             = 300
	DefaultWebSearchProvider              = "auto"
	DefaultInterfaceLayout                = "software_engineering"
	DefaultQueueMode                      = "queue"
	DefaultComposerSendKey                = "enter"
	MaxShellEnvVars                       = 64
	MaxShellEnvValueBytes                 = 8 * 1024
	DefaultMaxDownloadBytes         int64 = 50 * 1024 * 1024
	MaxAllowedDownloadBytes         int64 = 256 * 1024 * 1024
	MaxSystemPromptBytes                  = 32 * 1024
)

var (
	ErrForbiddenWorkspace = errors.New("config: workspace root forbidden")
	ErrLockedSetting      = errors.New("config: security setting is disk-locked")
	ErrInvalidSetting     = errors.New("config: invalid setting value")
	ErrNonLoopbackURL     = errors.New("config: url must target loopback")
	ErrInvalidBootstrap   = errors.New("config: invalid stdin bootstrap payload")
)

// ApprovalMode defines the tool authorization posture for a session.
type ApprovalMode string

const (
	ModeReadOnly    ApprovalMode = "read-only"
	ModeAsk         ApprovalMode = "ask"
	ModeSandboxAuto ApprovalMode = "sandbox-auto"
	ModeAuto        ApprovalMode = "auto"
	// ModeFullAccess is disk opt-in only (locked.allow_full_access): it forces Host
	// scope, skips the Decision Model rails, and still enforces hard red-lines, ask
	// rules, and the destructive-operation sniff.
	ModeFullAccess ApprovalMode = "full-access"
)

// Valid reports whether m is one of the defined approval modes.
func (m ApprovalMode) Valid() bool {
	switch m {
	case ModeReadOnly, ModeAsk, ModeSandboxAuto, ModeAuto, ModeFullAccess:
		return true
	default:
		return false
	}
}

// IsUIAllowed reports whether m may be selected from browser UI or HTTP PATCH.
func (m ApprovalMode) IsUIAllowed() bool {
	switch m {
	case ModeReadOnly, ModeAsk, ModeSandboxAuto:
		return true
	default:
		return false
	}
}

// ErgonomicSettings holds user-tunable settings modifiable via HTTP PATCH.
type ErgonomicSettings struct {
	DefaultApprovalMode      ApprovalMode      `json:"default_approval_mode"`
	MaxStepsPerTurn          int               `json:"max_steps_per_turn"`
	MaxConsecutiveToolErrors int               `json:"max_consecutive_tool_errors"`
	CompactionThresholdRatio float64           `json:"compaction_threshold_ratio"`
	ToolTimeoutSeconds       int               `json:"tool_timeout_seconds"`
	ScratchTTLDays           int               `json:"scratch_ttl_days"`
	MaxConcurrentAutomations int               `json:"max_concurrent_automations"`
	DefaultSystemPrompt      string            `json:"default_system_prompt"`
	DefaultReasoningEffort   string            `json:"default_reasoning_effort"`
	DefaultTemperature       *float64          `json:"default_temperature"`
	DefaultWebTools          bool              `json:"default_web_tools"`
	WebSearchProvider        string            `json:"web_search_provider"`
	InterfaceLayout          string            `json:"interface_layout"`
	DefaultQueueMode         string            `json:"default_queue_mode"`
	ComposerSendKey          string            `json:"composer_send_key"`
	SandboxEnabled           bool              `json:"sandbox_enabled"`
	ShellEnvVars             map[string]string `json:"shell_env_vars"`
}

// MaskedShellEnvVar exposes metadata for a stored global env var without leaking its value.
type MaskedShellEnvVar struct {
	Key    string `json:"key"`
	Set    bool   `json:"set"`
	Length int    `json:"length"`
}

// MaskedShellEnvVars returns sorted key metadata for ShellEnvVars with zero plaintext values.
func (e ErgonomicSettings) MaskedShellEnvVars() []MaskedShellEnvVar {
	if len(e.ShellEnvVars) == 0 {
		return []MaskedShellEnvVar{}
	}
	keys := make([]string, 0, len(e.ShellEnvVars))
	for k := range e.ShellEnvVars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]MaskedShellEnvVar, 0, len(keys))
	for _, k := range keys {
		out = append(out, MaskedShellEnvVar{
			Key:    k,
			Set:    true,
			Length: len(e.ShellEnvVars[k]),
		})
	}
	return out
}

// ToolRules defines disk-locked shell policy glob lists.
type ToolRules struct {
	Deny  []string `json:"deny"`
	Ask   []string `json:"ask"`
	Allow []string `json:"allow"`
}

// LockedSettings holds security-sensitive policy keys editable only on disk or CLI.
type LockedSettings struct {
	EngineURL               string    `json:"engine_url"`
	AllowAutoMode           bool      `json:"allow_auto_mode"`
	AllowUnsandboxedExec    bool      `json:"allow_unsandboxed_exec"`
	AllowFullAccess         bool      `json:"allow_full_access"`
	ShellEnvAllowlist       []string  `json:"shell_env_allowlist"`
	ToolRules               ToolRules `json:"tool_rules"`
	AllowedWorkspaceRoots   []string  `json:"allowed_workspace_roots"`
	SandboxExtraReadPaths   []string  `json:"sandbox_extra_read_paths"`
	SandboxExtraWritePaths  []string  `json:"sandbox_extra_write_paths"`
	ApprovalTTLSeconds      int       `json:"approval_ttl_seconds"`
	AllowWebTools           bool      `json:"allow_web_tools"`
	AllowBackgroundLoopback bool      `json:"allow_loopback_background"`
	WebSearchEndpoint       string    `json:"web_search_endpoint"`
	WebDomainAllowlist      []string  `json:"web_domain_allowlist"`
	WebDomainDenylist       []string  `json:"web_domain_denylist"`
	BrowserURLAllowlist     []string  `json:"browser_url_allowlist"`
	BrowserURLDenylist      []string  `json:"browser_url_denylist"`
	MaxDownloadBytes        int64     `json:"max_download_bytes"`
}

// Settings represents the full GET /v1/agent/settings payload and on-disk settings.json.
type Settings struct {
	Version      int               `json:"version"`
	Ergonomic    ErgonomicSettings `json:"ergonomic"`
	Locked       LockedSettings    `json:"locked"`
	LockedKeys   []string          `json:"locked_keys"`
	SettingsPath string            `json:"settings_path"`
	UpdatedAt    time.Time         `json:"updated_at"`
}

type diskSettings struct {
	Version   int               `json:"version"`
	Ergonomic ErgonomicSettings `json:"ergonomic"`
	Locked    LockedSettings    `json:"locked"`
}

// Optional represents a tri-state JSON patch field: omitted, explicit null, or non-null value.
type Optional[T any] struct {
	Set   bool
	Value *T
}

// UnmarshalJSON decodes null as Set=true, Value=nil and values as Set=true, Value=&v.
func (o *Optional[T]) UnmarshalJSON(data []byte) error {
	o.Set = true
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		o.Value = nil
		return nil
	}
	var v T
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return err
	}
	o.Value = &v
	return nil
}

// SettingsPatch carries partial ergonomic updates submitted via PATCH /v1/agent/settings.
type SettingsPatch struct {
	DefaultApprovalMode      *ApprovalMode     `json:"default_approval_mode,omitempty"`
	MaxStepsPerTurn          *int              `json:"max_steps_per_turn,omitempty"`
	MaxConsecutiveToolErrors *int              `json:"max_consecutive_tool_errors,omitempty"`
	CompactionThresholdRatio *float64          `json:"compaction_threshold_ratio,omitempty"`
	ToolTimeoutSeconds       *int              `json:"tool_timeout_seconds,omitempty"`
	ScratchTTLDays           *int              `json:"scratch_ttl_days,omitempty"`
	MaxConcurrentAutomations *int              `json:"max_concurrent_automations,omitempty"`
	DefaultSystemPrompt      *string           `json:"default_system_prompt,omitempty"`
	DefaultReasoningEffort   *string           `json:"default_reasoning_effort,omitempty"`
	DefaultTemperature       Optional[float64] `json:"default_temperature"`
	DefaultWebTools          *bool             `json:"default_web_tools,omitempty"`
	WebSearchProvider        *string           `json:"web_search_provider,omitempty"`
	InterfaceLayout          *string           `json:"interface_layout,omitempty"`
	DefaultQueueMode         *string           `json:"default_queue_mode,omitempty"`
	ComposerSendKey          *string           `json:"composer_send_key,omitempty"`
	SandboxEnabled           *bool             `json:"sandbox_enabled,omitempty"`
	// AllowFullAccess maps to the disk policy key locked.allow_full_access. It is
	// the only locked key intentionally PATCH-able (Web UI toggle with an explicit
	// confirmation dialog); the server audit-logs every change.
	AllowFullAccess    *bool             `json:"allow_full_access,omitempty"`
	ShellEnvVarsSet    map[string]string `json:"shell_env_vars_set,omitempty"`
	ShellEnvVarsDelete []string          `json:"shell_env_vars_delete,omitempty"`
}

// LockedKeys returns a defensive copy of the disk-locked setting key names.
func LockedKeys() []string {
	return []string{
		"engine_url",
		"allow_auto_mode",
		"allow_unsandboxed_exec",
		"shell_env_allowlist",
		"tool_rules",
		"allowed_workspace_roots",
		"sandbox_extra_read_paths",
		"sandbox_extra_write_paths",
		"approval_ttl_seconds",
		"allow_web_tools",
		"allow_loopback_background",
		"web_search_endpoint",
		"web_domain_allowlist",
		"web_domain_denylist",
		"browser_url_allowlist",
		"browser_url_denylist",
		"max_download_bytes",
	}
}

// DefaultSettings returns a fresh Settings value populated with v1.0 defaults.
func DefaultSettings(settingsPath string) Settings {
	return Settings{
		Version: CurrentSettingsVersion,
		Ergonomic: ErgonomicSettings{
			DefaultApprovalMode:      ModeSandboxAuto,
			MaxStepsPerTurn:          DefaultMaxStepsPerTurn,
			MaxConsecutiveToolErrors: DefaultMaxConsecutiveToolErrors,
			CompactionThresholdRatio: DefaultCompactionThresholdRatio,
			ToolTimeoutSeconds:       DefaultToolTimeoutSeconds,
			ScratchTTLDays:           DefaultScratchTTLDays,
			MaxConcurrentAutomations: DefaultMaxConcurrentAutomations,
			DefaultSystemPrompt:      "",
			DefaultReasoningEffort:   DefaultReasoningEffort,
			DefaultTemperature:       nil,
			DefaultWebTools:          false,
			WebSearchProvider:        DefaultWebSearchProvider,
			InterfaceLayout:          DefaultInterfaceLayout,
			DefaultQueueMode:         DefaultQueueMode,
			ComposerSendKey:          DefaultComposerSendKey,
			SandboxEnabled:           true,
			ShellEnvVars:             map[string]string{},
		},
		Locked: LockedSettings{
			EngineURL:            DefaultEngineURL,
			AllowAutoMode:        false,
			AllowUnsandboxedExec: true,
			AllowFullAccess:      false,
			ShellEnvAllowlist:    []string{},
			ToolRules: ToolRules{
				Deny:  []string{},
				Ask:   []string{},
				Allow: []string{"git status", "git diff*", "go test*"},
			},
			AllowedWorkspaceRoots:   []string{},
			SandboxExtraReadPaths:   []string{},
			SandboxExtraWritePaths:  []string{},
			ApprovalTTLSeconds:      DefaultApprovalTTLSeconds,
			AllowWebTools:           true,
			AllowBackgroundLoopback: false,
			WebSearchEndpoint:       "",
			WebDomainAllowlist:      []string{},
			WebDomainDenylist:       []string{},
			BrowserURLAllowlist:     []string{},
			BrowserURLDenylist:      []string{},
			MaxDownloadBytes:        DefaultMaxDownloadBytes,
		},
		LockedKeys:   LockedKeys(),
		SettingsPath: settingsPath,
	}
}

// DecodeSettingsPatch parses a flat PATCH /v1/agent/settings JSON body, returning ErrLockedSetting
// for disk-locked keys or auto mode, and ErrInvalidSetting for unknown or malformed fields.
func DecodeSettingsPatch(raw []byte) (SettingsPatch, error) {
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		return SettingsPatch{}, fmt.Errorf("%w: %w", ErrInvalidSetting, err)
	}
	if rawMap == nil {
		return SettingsPatch{}, fmt.Errorf("%w: patch body must be a JSON object", ErrInvalidSetting)
	}

	locked := LockedKeys()
	for key := range rawMap {
		if slices.Contains(locked, key) || key == "locked" || key == "version" {
			return SettingsPatch{}, fmt.Errorf("%w: %s", ErrLockedSetting, key)
		}
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var patch SettingsPatch
	if err := dec.Decode(&patch); err != nil {
		return SettingsPatch{}, fmt.Errorf("%w: %w", ErrInvalidSetting, err)
	}
	if err := ensureEOF(dec); err != nil {
		return SettingsPatch{}, fmt.Errorf("%w: %w", ErrInvalidSetting, err)
	}
	if patch.DefaultApprovalMode != nil && *patch.DefaultApprovalMode == ModeAuto {
		return SettingsPatch{}, fmt.Errorf("%w: default_approval_mode=auto requires disk opt-in", ErrLockedSetting)
	}
	return patch, nil
}

// ValidateErgonomic enforces Spec 02 §5.5 bounds on ergonomic settings.
func ValidateErgonomic(e ErgonomicSettings, locked LockedSettings) error {
	if !e.DefaultApprovalMode.Valid() {
		return fmt.Errorf("%w: invalid default_approval_mode %q", ErrInvalidSetting, e.DefaultApprovalMode)
	}
	if e.DefaultApprovalMode == ModeAuto && !locked.AllowAutoMode {
		return fmt.Errorf("%w: auto mode requires locked.allow_auto_mode=true", ErrLockedSetting)
	}
	if e.DefaultApprovalMode == ModeFullAccess && !locked.AllowFullAccess {
		return fmt.Errorf("%w: full-access mode requires locked.allow_full_access=true", ErrLockedSetting)
	}
	if err := validateErgonomicLimits(e); err != nil {
		return err
	}
	if len(e.DefaultSystemPrompt) > MaxSystemPromptBytes {
		return fmt.Errorf("%w: default_system_prompt exceeds %d bytes", ErrInvalidSetting, MaxSystemPromptBytes)
	}
	if !isValidReasoningEffort(e.DefaultReasoningEffort) {
		return fmt.Errorf("%w: invalid default_reasoning_effort %q", ErrInvalidSetting, e.DefaultReasoningEffort)
	}
	if !isValidWebSearchProvider(e.WebSearchProvider) {
		return fmt.Errorf("%w: invalid web_search_provider %q", ErrInvalidSetting, e.WebSearchProvider)
	}
	if err := validateErgonomicUIAndEnv(e); err != nil {
		return err
	}
	return validateOptionalTemperature(e.DefaultTemperature)
}

func validateErgonomicUIAndEnv(e ErgonomicSettings) error {
	switch e.InterfaceLayout {
	case "software_engineering", "knowledge_work":
	default:
		return fmt.Errorf("%w: invalid interface_layout %q", ErrInvalidSetting, e.InterfaceLayout)
	}
	switch e.DefaultQueueMode {
	case "queue", "steer":
	default:
		return fmt.Errorf("%w: invalid default_queue_mode %q", ErrInvalidSetting, e.DefaultQueueMode)
	}
	switch e.ComposerSendKey {
	case "enter", "cmd_enter":
	default:
		return fmt.Errorf("%w: invalid composer_send_key %q", ErrInvalidSetting, e.ComposerSendKey)
	}
	if len(e.ShellEnvVars) > MaxShellEnvVars {
		return fmt.Errorf("%w: shell_env_vars exceeds limit of %d entries", ErrInvalidSetting, MaxShellEnvVars)
	}
	for k, v := range e.ShellEnvVars {
		if !IsAllowedEnvKey(k) {
			return fmt.Errorf("%w: shell_env_vars key %q is invalid or forbidden", ErrInvalidSetting, k)
		}
		if len(v) > MaxShellEnvValueBytes {
			return fmt.Errorf("%w: shell_env_vars[%q] exceeds %d bytes", ErrInvalidSetting, k, MaxShellEnvValueBytes)
		}
		if strings.ContainsRune(v, '\x00') {
			return fmt.Errorf("%w: shell_env_vars[%q] contains NUL byte", ErrInvalidSetting, k)
		}
	}
	return nil
}

func validateErgonomicLimits(e ErgonomicSettings) error {
	if e.MaxStepsPerTurn < 0 || e.MaxStepsPerTurn > 100 {
		return fmt.Errorf("%w: max_steps_per_turn must be 0 (unbounded) or 1..100", ErrInvalidSetting)
	}
	if e.MaxConsecutiveToolErrors < 1 || e.MaxConsecutiveToolErrors > 10 {
		return fmt.Errorf("%w: max_consecutive_tool_errors must be 1..10", ErrInvalidSetting)
	}
	if math.IsNaN(e.CompactionThresholdRatio) || e.CompactionThresholdRatio < 0.50 || e.CompactionThresholdRatio > 0.90 {
		return fmt.Errorf("%w: compaction_threshold_ratio must be 0.50..0.90", ErrInvalidSetting)
	}
	return validateErgonomicRuntimeLimits(e)
}

func validateErgonomicRuntimeLimits(e ErgonomicSettings) error {
	if e.ToolTimeoutSeconds < 5 || e.ToolTimeoutSeconds > 600 {
		return fmt.Errorf("%w: tool_timeout_seconds must be 5..600", ErrInvalidSetting)
	}
	if e.ScratchTTLDays < 1 || e.ScratchTTLDays > 90 {
		return fmt.Errorf("%w: scratch_ttl_days must be 1..90", ErrInvalidSetting)
	}
	if e.MaxConcurrentAutomations < MinConcurrentAutomations || e.MaxConcurrentAutomations > MaxAllowedConcurrentAutomations {
		return fmt.Errorf("%w: max_concurrent_automations must be %d..%d", ErrInvalidSetting, MinConcurrentAutomations, MaxAllowedConcurrentAutomations)
	}
	return nil
}

func validateOptionalTemperature(temp *float64) error {
	if temp == nil {
		return nil
	}
	t := *temp
	if math.IsNaN(t) || math.IsInf(t, 0) || t < 0.0 || t > 2.0 {
		return fmt.Errorf("%w: default_temperature must be 0.0..2.0", ErrInvalidSetting)
	}
	return nil
}

// ValidateLocked enforces Spec 02 §5.2 & §5.5 bounds on disk-locked settings.
func ValidateLocked(l LockedSettings) error {
	if _, err := ValidateLoopbackURL(l.EngineURL); err != nil {
		return err
	}
	if l.ApprovalTTLSeconds < 30 || l.ApprovalTTLSeconds > 1800 {
		return fmt.Errorf("%w: approval_ttl_seconds must be 30..1800", ErrInvalidSetting)
	}
	for _, key := range l.ShellEnvAllowlist {
		if !IsAllowedEnvKey(key) {
			return fmt.Errorf("%w: shell_env_allowlist entry %q is invalid or forbidden", ErrInvalidSetting, key)
		}
	}
	for _, p := range l.SandboxExtraReadPaths {
		if _, err := ValidateExtraReadPath(p); err != nil {
			return err
		}
	}
	for _, p := range l.SandboxExtraWritePaths {
		if _, err := ValidateExtraWritePath(p); err != nil {
			return err
		}
	}
	return validateLockedWeb(l)
}

func validateLockedWeb(l LockedSettings) error {
	if strings.TrimSpace(l.WebSearchEndpoint) != "" {
		if err := validateHTTPURL(l.WebSearchEndpoint); err != nil {
			return fmt.Errorf("%w: invalid web_search_endpoint: %w", ErrInvalidSetting, err)
		}
	}
	for _, rule := range l.WebDomainAllowlist {
		if err := validateDomainRule(rule); err != nil {
			return fmt.Errorf("%w: web_domain_allowlist: %w", ErrInvalidSetting, err)
		}
	}
	for _, rule := range l.WebDomainDenylist {
		if err := validateDomainRule(rule); err != nil {
			return fmt.Errorf("%w: web_domain_denylist: %w", ErrInvalidSetting, err)
		}
	}
	if err := validateBrowserURLRules(l); err != nil {
		return err
	}
	if l.MaxDownloadBytes != 0 && (l.MaxDownloadBytes < 1024 || l.MaxDownloadBytes > MaxAllowedDownloadBytes) {
		return fmt.Errorf("%w: max_download_bytes must be 0 or 1024..%d", ErrInvalidSetting, MaxAllowedDownloadBytes)
	}
	return nil
}

func validateBrowserURLRules(l LockedSettings) error {
	for _, rule := range l.BrowserURLAllowlist {
		if err := validateURLOrDomainRule(rule); err != nil {
			return fmt.Errorf("%w: browser_url_allowlist: %w", ErrInvalidSetting, err)
		}
	}
	for _, rule := range l.BrowserURLDenylist {
		if err := validateURLOrDomainRule(rule); err != nil {
			return fmt.Errorf("%w: browser_url_denylist: %w", ErrInvalidSetting, err)
		}
	}
	return nil
}

func isValidWebSearchProvider(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", "auto", "exa", "tavily", "brave", "searxng", "ddg":
		return true
	default:
		return false
	}
}

func validateHTTPURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return errors.New("url must use http or https with non-empty host")
	}
	return nil
}

func validateDomainRule(rule string) error {
	trimmed := strings.TrimSpace(rule)
	if trimmed == "" {
		return errors.New("domain rule must not be empty")
	}
	if strings.Contains(trimmed, "://") || strings.ContainsAny(trimmed, " \t\r\n/") {
		return fmt.Errorf("invalid domain rule %q", rule)
	}
	return nil
}

func validateURLOrDomainRule(rule string) error {
	trimmed := strings.TrimSpace(rule)
	if trimmed == "" {
		return errors.New("browser URL rule must not be empty")
	}
	if strings.ContainsAny(trimmed, " \t\r\n") {
		return fmt.Errorf("invalid browser URL rule %q", rule)
	}
	if strings.Contains(trimmed, "://") {
		return validateHTTPURL(trimmed)
	}
	return validateDomainRule(trimmed)
}

// IsAllowedEnvKey checks that key matches ^[A-Z0-9_]+$ and is not a hard-blocked or sandbox-managed env var.
func IsAllowedEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i := range len(key) {
		c := key[i]
		isUpper := c >= 'A' && c <= 'Z'
		isDigit := c >= '0' && c <= '9'
		if !isUpper && !isDigit && c != '_' {
			return false
		}
	}
	if strings.HasPrefix(key, "DYLD_") || strings.HasPrefix(key, "LD_") {
		return false
	}
	return !isForbiddenEnvKey(key)
}

func isForbiddenEnvKey(key string) bool {
	switch key {
	case "QWG_API_KEY", "QWG_AGENT_TOKEN", "BASH_ENV", "ENV", "ZDOTDIR", "IFS",
		"HOME", "PATH", "TMPDIR", "GOCACHE", "GOPATH", "GOMODCACHE",
		"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME",
		"GIT_CONFIG_GLOBAL", "GIT_CONFIG_NOSYSTEM", "GIT_TERMINAL_PROMPT",
		"PYTHONDONTWRITEBYTECODE", "NO_COLOR", "TERM", "LC_ALL", "LANG",
		"GOFLAGS", "DEVELOPER_DIR", "SDKROOT",
		"EXA_API_KEY", "TAVILY_API_KEY", "BRAVE_SEARCH_API_KEY", "SEARXNG_URL":
		return true
	default:
		return false
	}
}

func isValidReasoningEffort(effort string) bool {
	switch effort {
	case "inherit", "auto", "off", "low", "medium", "high", "xhigh":
		return true
	default:
		return false
	}
}

func cloneSettings(s Settings) Settings {
	out := s
	if s.Ergonomic.DefaultTemperature != nil {
		v := *s.Ergonomic.DefaultTemperature
		out.Ergonomic.DefaultTemperature = &v
	}
	if len(s.Ergonomic.ShellEnvVars) == 0 {
		out.Ergonomic.ShellEnvVars = map[string]string{}
	} else {
		out.Ergonomic.ShellEnvVars = maps.Clone(s.Ergonomic.ShellEnvVars)
	}
	out.Locked.ShellEnvAllowlist = nonNilClone(s.Locked.ShellEnvAllowlist)
	out.Locked.ToolRules.Deny = nonNilClone(s.Locked.ToolRules.Deny)
	out.Locked.ToolRules.Ask = nonNilClone(s.Locked.ToolRules.Ask)
	out.Locked.ToolRules.Allow = nonNilClone(s.Locked.ToolRules.Allow)
	out.Locked.AllowedWorkspaceRoots = nonNilClone(s.Locked.AllowedWorkspaceRoots)
	out.Locked.SandboxExtraReadPaths = nonNilClone(s.Locked.SandboxExtraReadPaths)
	out.Locked.SandboxExtraWritePaths = nonNilClone(s.Locked.SandboxExtraWritePaths)
	out.Locked.WebDomainAllowlist = nonNilClone(s.Locked.WebDomainAllowlist)
	out.Locked.WebDomainDenylist = nonNilClone(s.Locked.WebDomainDenylist)
	out.Locked.BrowserURLAllowlist = nonNilClone(s.Locked.BrowserURLAllowlist)
	out.Locked.BrowserURLDenylist = nonNilClone(s.Locked.BrowserURLDenylist)
	out.LockedKeys = LockedKeys()
	return out
}

func nonNilClone(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	return slices.Clone(in)
}

func ensureEOF(dec *json.Decoder) error {
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON token")
		}
		return err
	}
	return nil
}
