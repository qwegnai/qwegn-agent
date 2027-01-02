package automation

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/vault"
)

const (
	// DefaultSoftNofileLimit is the fallback soft RLIMIT_NOFILE when Deps.SoftNofileLimit <= 0.
	DefaultSoftNofileLimit = 4096
	// MaxWatchedDirsPerAutomation caps watched directories per fs_watch automation.
	MaxWatchedDirsPerAutomation = 128
	// HardMaxGlobalWatchedDirs caps total kqueue directory FDs across all automations.
	HardMaxGlobalWatchedDirs = 256
	// MaxFilterExprBytes caps safe expr filter string length.
	MaxFilterExprBytes = 512
	// MaxWebhookPayloadBytes caps raw incoming webhook bodies.
	MaxWebhookPayloadBytes = 64 * 1024
	// DefaultIdleTimeoutSec is the default agent turn idle watchdog timeout.
	DefaultIdleTimeoutSec = 600
	// AutoPauseFailureThreshold is the consecutive failure count that triggers auto-pause.
	AutoPauseFailureThreshold = 3
)

var (
	// ErrInvalidAutomation reports validation failures on automation drafts or configs.
	ErrInvalidAutomation = errors.New("automation: invalid configuration")
	// ErrWebhookAuth reports missing, expired, replayed, or invalid webhook HMAC signatures.
	ErrWebhookAuth = errors.New("automation: webhook authentication failed")
	// ErrWebhookRateLimited reports per-slug webhook rate limit exhaustion.
	ErrWebhookRateLimited = errors.New("automation: webhook rate limited")
	// ErrEnabledEditForbidden reports manage_automation update_draft targeting an enabled automation.
	ErrEnabledEditForbidden = errors.New("automation: disable automation before editing draft via tool")
	// ErrWorkspaceScopeMismatch reports a tool action targeting a different workspace.
	ErrWorkspaceScopeMismatch = errors.New("automation: workspace scope mismatch")
	// ErrWorkspaceBusy reports a workspace already executing another turn.
	ErrWorkspaceBusy = errors.New("automation: workspace is busy")
)

// CronTriggerConfig configures cron-based triggers.
type CronTriggerConfig struct {
	Expr          string `json:"expr"`
	Timezone      string `json:"timezone,omitempty"`
	GraceMS       int64  `json:"grace_ms,omitempty"`
	MisfirePolicy string `json:"misfire_policy,omitempty"` // "run_once" | "skip"
}

// IntervalTriggerConfig configures fixed-interval triggers (>= 1m).
type IntervalTriggerConfig struct {
	Every         string `json:"every"`
	GraceMS       int64  `json:"grace_ms,omitempty"`
	MisfirePolicy string `json:"misfire_policy,omitempty"`
}

// OneshotTriggerConfig configures one-time RFC3339 triggers.
type OneshotTriggerConfig struct {
	RunAt         string `json:"run_at"`
	Timezone      string `json:"timezone,omitempty"`
	GraceMS       int64  `json:"grace_ms,omitempty"`
	MisfirePolicy string `json:"misfire_policy,omitempty"`
}

// FSWatchTriggerConfig configures filesystem watch triggers.
type FSWatchTriggerConfig struct {
	RootDir    string   `json:"root_dir,omitempty"`
	Include    []string `json:"include,omitempty"`
	Exclude    []string `json:"exclude,omitempty"`
	Events     []string `json:"events,omitempty"`
	FilterExpr string   `json:"filter_expr,omitempty"`
	DebounceMS int      `json:"debounce_ms,omitempty"`
}

// WebhookTriggerConfig configures HMAC-authenticated local webhook triggers.
type WebhookTriggerConfig struct {
	Slug       string `json:"slug,omitempty"`
	FilterExpr string `json:"filter_expr,omitempty"`
}

// EventEnv is the immutable, method-free environment passed to safe expr filters.
// String fields are truncated to 4 KiB to bound evaluation memory and runtime.
type EventEnv struct {
	Timestamp      string            `expr:"timestamp" json:"timestamp"`
	TriggerKind    string            `expr:"trigger_kind" json:"trigger_kind"`
	AutomationID   string            `expr:"automation_id" json:"automation_id"`
	WorkspacePath  string            `expr:"workspace_path" json:"workspace_path"`
	Path           string            `expr:"path" json:"path"`
	ChangedFiles   []string          `expr:"changed_files" json:"changed_files"`
	Event          string            `expr:"event" json:"event"`
	WebhookPath    string            `expr:"webhook_path" json:"webhook_path"`
	WebhookBody    string            `expr:"webhook_body" json:"webhook_body"`
	WebhookHeaders map[string]string `expr:"webhook_headers" json:"webhook_headers"`
	Meta           map[string]string `expr:"meta" json:"meta"`
}

// DraftInput captures create/validate/update fields supplied by REST or manage_automation.
type DraftInput struct {
	Name                   string          `json:"name"`
	Description            string          `json:"description,omitempty"`
	ProjectID              *string         `json:"project_id,omitempty"`
	WorkspacePath          string          `json:"workspace_path,omitempty"`
	TriggerType            string          `json:"trigger_type"`
	TriggerConfig          json.RawMessage `json:"trigger_config,omitempty"`
	Prompt                 string          `json:"prompt"`
	GraphSpec              json.RawMessage `json:"graph_spec,omitempty"`
	SessionMode            string          `json:"session_mode,omitempty"`
	PolicyMode             string          `json:"policy_mode,omitempty"`
	ModelID                *string         `json:"model_id,omitempty"`
	ReasoningEffort        *string         `json:"reasoning_effort,omitempty"`
	PreflightScript        string          `json:"preflight_script,omitempty"`
	NoAgent                bool            `json:"no_agent,omitempty"`
	CheckpointGit          bool            `json:"checkpoint_git,omitempty"`
	AllowUnscreenedWebhook bool            `json:"allow_unscreened_webhook,omitempty"`
	SecretBindings         []string        `json:"secret_bindings,omitempty"`
	IdleTimeoutSec         int             `json:"idle_timeout_sec,omitempty"`
	RetentionRuns          int             `json:"retention_runs,omitempty"`
	MaxRunsPerHour         int             `json:"max_runs_per_hour,omitempty"`
	MaxSteps               int             `json:"max_steps,omitempty"`      // 0 = unbounded
	MaxTokensIn            int             `json:"max_tokens_in,omitempty"`  // 0 = unbounded
	MaxTokensOut           int             `json:"max_tokens_out,omitempty"` // 0 = unbounded
	MaxAttempts            int             `json:"max_attempts,omitempty"`   // 0 = default 2
	NotifyPolicy           string          `json:"notify_policy,omitempty"`
	AllowOnBattery         bool            `json:"allow_on_battery,omitempty"`
	WebhookSlug            string          `json:"webhook_slug,omitempty"`
}

// ValidateDraftResult reports normalized validation errors, next fire previews, and fs_watch stats.
type ValidateDraftResult struct {
	Valid              bool     `json:"valid"`
	Errors             []string `json:"errors,omitempty"`
	NormalizedType     string   `json:"normalized_type,omitempty"`
	NextFireTimes      []string `json:"next_fire_times,omitempty"`
	WatchedDirCount    int      `json:"watched_dir_count,omitempty"`
	IgnoredDirs        []string `json:"ignored_dirs,omitempty"`
	MatchedFilesSample []string `json:"matched_files_sample,omitempty"`
	FilterCompiled     bool     `json:"filter_compiled,omitempty"`
	SpecSHA256         string   `json:"spec_sha256,omitempty"`
}

// DryRunStartResult returns the run and interactive session created for a dry-run.
type DryRunStartResult struct {
	AutomationID string `json:"automation_id"`
	RunID        string `json:"run_id"`
	SessionID    string `json:"session_id"`
	TurnID       string `json:"turn_id"`
}

// StatusSummary captures live runtime counters for UI headers and dock badges.
type StatusSummary struct {
	EnabledCount      int  `json:"enabled_count"`
	ActiveRuns        int  `json:"active_runs"`
	MaxConcurrency    int  `json:"max_concurrency"`
	WatchedDirs       int  `json:"watched_dirs"`
	GlobalWatchBudget int  `json:"global_watch_budget"`
	LowPower          bool `json:"low_power"`
	InteractiveBusy   bool `json:"interactive_busy"`
}

// AutomationDetail bundles an automation with its scheduler job, grants, recent runs, and optional webhook secret prefix.
type AutomationDetail struct {
	Automation store.Automation        `json:"automation"`
	Scheduler  *store.SchedulerJob     `json:"scheduler,omitempty"`
	Grants     []store.AutomationGrant `json:"grants"`
	Runs       []store.AutomationRun   `json:"runs"`
	NextRunAt  *int64                  `json:"next_run_at_ms,omitempty"`
}

// RunDetail bundles one automation run with its 4-step pipeline records.
type RunDetail struct {
	Run   store.AutomationRun    `json:"run"`
	Steps []store.AutomationStep `json:"steps"`
}

// WebhookRequest carries raw HTTP webhook request inputs for HMAC verification and dispatch.
type WebhookRequest struct {
	Slug      string
	Timestamp string
	Signature string
	Headers   map[string]string
	Body      []byte
}

// WebhookResult reports the accepted run ID for an authenticated webhook invocation.
type WebhookResult struct {
	AutomationID string `json:"automation_id"`
	RunID        string `json:"run_id"`
	Status       string `json:"status"`
}

// ScreenerClient screens untrusted webhook payloads against prompt injection.
type ScreenerClient interface {
	RerankScreen(ctx context.Context, req engine.RerankScreenRequest) (engine.RerankScreenResponse, error)
}

// Deps supplies all collaborators required by automation.Manager.
type Deps struct {
	Store           *store.Store
	Settings        *config.Manager
	Loop            *loop.Manager
	Hub             *loop.EventHub
	Runner          sandbox.Runner
	Screener        ScreenerClient
	Vault           *vault.Manager
	DataDir         string
	AgentDataDir    string
	RealHomeDir     string
	SoftNofileLimit int
	Logger          *slog.Logger
	NowFn           func() time.Time
}
