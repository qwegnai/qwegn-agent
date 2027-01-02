package automation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/vault"
)

// Manager orchestrates macOS-native background automations, watchers, webhooks, and dry-runs.
type Manager struct {
	store        *store.Store
	settings     *config.Manager
	loop         *loop.Manager
	hub          *loop.EventHub
	runner       sandbox.Runner
	screener     ScreenerClient
	vault        *vault.Manager
	dataDir      string
	agentDataDir string
	realHomeDir  string
	softNofile   int
	logger       *slog.Logger
	nowFn        func() time.Time

	auth    *webhookAuth
	watcher *fsWatchManager
	wakeCh  chan struct{}
	pokeCh  chan struct{}

	lowPower atomic.Bool

	mu            sync.Mutex
	started       bool
	stopping      bool
	stopLoops     context.CancelFunc
	activeWorkers int
	activeCancels map[string]context.CancelFunc
	wg            sync.WaitGroup
}

// NewManager constructs an automation Manager without launching background goroutines.
func NewManager(deps Deps) (*Manager, error) {
	if deps.Store == nil || deps.Settings == nil || deps.DataDir == "" {
		return nil, errors.New("automation: store, settings, and dataDir are required")
	}
	nowFn := deps.NowFn
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	agentDataDir := deps.AgentDataDir
	if agentDataDir == "" {
		agentDataDir = filepath.Dir(filepath.Clean(deps.DataDir))
	}
	softNofile := deps.SoftNofileLimit
	if softNofile <= 0 {
		softNofile = DefaultSoftNofileLimit
	}
	auth, err := newWebhookAuth(deps.DataDir, nowFn)
	if err != nil {
		return nil, err
	}
	m := &Manager{
		store:         deps.Store,
		settings:      deps.Settings,
		loop:          deps.Loop,
		hub:           deps.Hub,
		runner:        deps.Runner,
		screener:      deps.Screener,
		vault:         deps.Vault,
		dataDir:       filepath.Clean(deps.DataDir),
		agentDataDir:  filepath.Clean(agentDataDir),
		realHomeDir:   deps.RealHomeDir,
		softNofile:    softNofile,
		logger:        logger,
		nowFn:         nowFn,
		auth:          auth,
		wakeCh:        make(chan struct{}, 1),
		pokeCh:        make(chan struct{}, 1),
		activeCancels: make(map[string]context.CancelFunc),
	}
	watcher, err := newFSWatchManager(softNofile, nowFn, logger, m.handleFSWatchFire)
	if err != nil {
		return nil, err
	}
	m.watcher = watcher
	return m, nil
}

// Start activates the scheduler loop, fsnotify watcher, and worker pool.
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return nil
	}
	m.started = true
	loopCtx, cancel := context.WithCancel(context.Background())
	m.stopLoops = cancel
	m.mu.Unlock()

	if autos, err := m.store.ListAutomations(ctx, ""); err == nil {
		for _, a := range autos {
			if a.Enabled && a.TriggerType == store.TriggerFSWatch {
				if wErr := m.watcher.register(a); wErr != nil {
					m.logger.Warn("automation: failed to register watcher on boot", "automation_id", a.ID, "err", wErr)
				}
			}
		}
	}

	m.wg.Go(func() { m.watcher.run(loopCtx) })
	m.wg.Go(func() { m.runSchedulerLoop(loopCtx) })
	m.wg.Go(func() { m.runWorkerLoop(loopCtx) })
	return nil
}

// Shutdown executes two-stage teardown: stops loops/watchers, cancels active workers, and waits up to ctx.
func (m *Manager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	m.stopping = true
	cancelLoops := m.stopLoops
	cancels := make([]context.CancelFunc, 0, len(m.activeCancels))
	for _, fn := range m.activeCancels {
		cancels = append(cancels, fn)
	}
	m.mu.Unlock()

	if cancelLoops != nil {
		cancelLoops()
	}
	if m.watcher != nil {
		m.watcher.close()
	}
	for _, fn := range cancels {
		fn()
	}

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// NotifySystemWake triggers an immediate scheduler check after macOS wake from sleep.
func (m *Manager) NotifySystemWake() {
	select {
	case m.wakeCh <- struct{}{}:
	default:
	}
	m.pokeWorker()
}

// UpdatePowerState updates the macOS Low Power Mode flag for battery-aware scheduling.
func (m *Manager) UpdatePowerState(lowPower bool) {
	m.lowPower.Store(lowPower)
	if !lowPower {
		m.pokeWorker()
	}
}

// StatusSummary returns live runtime metrics for the WebUI dock and drawer headers.
func (m *Manager) StatusSummary(ctx context.Context) StatusSummary {
	autos, _ := m.store.ListAutomations(ctx, "")
	enabled := 0
	for _, a := range autos {
		if a.Enabled {
			enabled++
		}
	}
	m.mu.Lock()
	active := m.activeWorkers
	m.mu.Unlock()
	watched := 0
	budget := globalWatchBudget(m.softNofile)
	if m.watcher != nil {
		watched = m.watcher.watchedDirCount()
		budget = m.watcher.globalBudget()
	}
	return StatusSummary{
		EnabledCount:      enabled,
		ActiveRuns:        active,
		MaxConcurrency:    m.maxConcurrency(),
		WatchedDirs:       watched,
		GlobalWatchBudget: budget,
		LowPower:          m.lowPower.Load(),
		InteractiveBusy:   m.loop != nil && m.loop.HasInteractiveActiveRun(),
	}
}

// Validate checks a draft automation specification without persisting it.
func (m *Manager) Validate(draft DraftInput) ValidateDraftResult {
	res, _ := ValidateDraft(draft, m.realHomeDir, m.settings.Get().Locked.ToolRules, m.softNofile, m.nowFn().UTC())
	return res
}

// List returns automations filtered optionally by workspacePath.
func (m *Manager) List(ctx context.Context, workspacePath string) ([]store.Automation, error) {
	return m.store.ListAutomations(ctx, workspacePath)
}

// GetDetail returns one automation along with scheduler state, grants, and recent runs.
func (m *Manager) GetDetail(ctx context.Context, id string) (AutomationDetail, error) {
	a, err := m.store.GetAutomation(ctx, id)
	if err != nil {
		return AutomationDetail{}, err
	}
	sj, _ := m.store.GetSchedulerJob(ctx, id)
	grants, _ := m.store.ListAutomationGrants(ctx, id)
	runs, _ := m.store.ListAutomationRuns(ctx, id, 25)
	var nextMS *int64
	if sj != nil {
		nextMS = sj.NextRunAtMS
	}
	return AutomationDetail{Automation: a, Scheduler: sj, Grants: grants, Runs: runs, NextRunAt: nextMS}, nil
}

// Create validates and inserts a new automation (always created DISABLED).
func (m *Manager) Create(ctx context.Context, draft DraftInput) (store.Automation, error) {
	res, sched := ValidateDraft(draft, m.realHomeDir, m.settings.Get().Locked.ToolRules, m.softNofile, m.nowFn().UTC())
	if !res.Valid {
		return store.Automation{}, fmt.Errorf("%w: %s", ErrInvalidAutomation, strings.Join(res.Errors, "; "))
	}
	if err := m.validateSecretBindingsPolicy(ctx, draft.SecretBindings, draft.AllowUnscreenedWebhook, false); err != nil {
		return store.Automation{}, err
	}
	a := draftToAutomation(draft)
	if a.TriggerType == store.TriggerWebhook && a.WebhookSlug == nil {
		slug := "hook-" + strings.ToLower(store.NewID()[:12])
		a.WebhookSlug = &slug
	}
	created, err := m.store.CreateAutomation(ctx, a, sched)
	if err != nil {
		return store.Automation{}, err
	}
	m.publishAutomationEvent("automation.updated", created.ID, map[string]any{"enabled": false})
	return created, nil
}

// Update applies a partial patch to an automation (auto-disabling when executable fields change).
func (m *Manager) Update(ctx context.Context, id string, patch store.AutomationPatch) (store.Automation, bool, error) {
	if err := m.validatePatchSecretPolicy(ctx, id, &patch); err != nil {
		return store.Automation{}, false, err
	}
	if patch.GraphSpecJSON != nil && strings.TrimSpace(*patch.GraphSpecJSON) != "" {
		existing, err := m.store.GetAutomation(ctx, id)
		if err != nil {
			return store.Automation{}, false, err
		}
		pm := existing.PolicyMode
		if patch.PolicyMode != nil {
			pm = *patch.PolicyMode
		}
		canon, errs := validateAutomationGraphSpec(
			json.RawMessage(*patch.GraphSpecJSON),
			pm,
			m.realHomeDir,
			m.settings.Get().Locked.ToolRules,
		)
		if len(errs) > 0 {
			return store.Automation{}, false, fmt.Errorf("%w: %s", ErrInvalidAutomation, strings.Join(errs, "; "))
		}
		patch.GraphSpecJSON = &canon
	}
	updated, disabled, err := m.store.UpdateAutomation(ctx, id, patch, nil)
	if err != nil {
		return store.Automation{}, false, err
	}
	if disabled && m.watcher != nil {
		m.watcher.unregister(id)
	}
	m.publishAutomationEvent("automation.updated", id, map[string]any{"enabled": updated.Enabled, "auto_disabled": disabled})
	return updated, disabled, nil
}

// Enable enforces TOCTOU expected_spec_sha256, validates watches/schedules, and activates the automation.
func (m *Manager) Enable(ctx context.Context, id, expectedSpecSHA256 string) (store.Automation, error) {
	a, err := m.store.GetAutomation(ctx, id)
	if err != nil {
		return store.Automation{}, err
	}
	if a.SpecSHA256 != expectedSpecSHA256 {
		return store.Automation{}, store.ErrAutomationSpecChanged
	}
	if err := m.validateSecretBindingsPolicy(ctx, parseBoundSecretsJSON(a.SecretBindingsJSON), a.AllowUnscreenedWebhook, true); err != nil {
		return store.Automation{}, err
	}
	if a.TriggerType == store.TriggerFSWatch {
		if err := m.watcher.register(a); err != nil {
			return store.Automation{}, err
		}
	}
	var nextMS *int64
	if sj, _ := m.store.GetSchedulerJob(ctx, id); sj != nil {
		if ms, _, ok := computeNextFireMS(a.TriggerType, *sj, m.nowFn().UTC()); ok {
			nextMS = ms
		}
	}
	enabled, err := m.store.EnableAutomation(ctx, id, expectedSpecSHA256, nextMS)
	if err != nil {
		if m.watcher != nil {
			m.watcher.unregister(id)
		}
		return store.Automation{}, err
	}
	m.publishAutomationEvent("automation.updated", id, map[string]any{"enabled": true})
	return enabled, nil
}

// Disable pauses an automation and releases its kqueue watches.
func (m *Manager) Disable(ctx context.Context, id string) (store.Automation, error) {
	a, err := m.store.DisableAutomation(ctx, id)
	if err != nil {
		return store.Automation{}, err
	}
	if m.watcher != nil {
		m.watcher.unregister(id)
	}
	m.publishAutomationEvent("automation.updated", id, map[string]any{"enabled": false})
	return a, nil
}

// Delete soft-deletes an automation, unregisters watches, and cancels active runs.
func (m *Manager) Delete(ctx context.Context, id string) error {
	if m.watcher != nil {
		m.watcher.unregister(id)
	}
	if err := m.store.DeleteAutomation(ctx, id); err != nil {
		return err
	}
	m.publishAutomationEvent("automation.updated", id, map[string]any{"deleted": true})
	return nil
}

// RunNow enqueues an immediate manual run for automation id.
func (m *Manager) RunNow(ctx context.Context, id string) (store.AutomationRun, error) {
	if _, err := m.store.GetAutomation(ctx, id); err != nil {
		return store.AutomationRun{}, err
	}
	reqID := "manual_" + store.NewID()
	run, err := m.store.EnqueueEventRunTx(ctx, id, "manual", &reqID, `{"trigger_kind":"manual"}`)
	if err != nil {
		return store.AutomationRun{}, err
	}
	m.publishAutomationEvent("automation.run.updated", id, map[string]any{"run_id": run.ID, "status": string(run.Status)})
	m.pokeWorker()
	return run, nil
}

// CancelRun cancels a queued or running automation run.
func (m *Manager) CancelRun(ctx context.Context, automationID, runID string) error {
	m.mu.Lock()
	cancel := m.activeCancels[runID]
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if err := m.store.CancelAutomationRun(ctx, automationID, runID); err != nil {
		return err
	}
	m.publishAutomationEvent("automation.run.updated", automationID, map[string]any{"run_id": runID, "status": string(store.AutoRunCancelled)})
	return nil
}

// ListRuns returns recent runs for automationID.
func (m *Manager) ListRuns(ctx context.Context, automationID string, limit int) ([]store.AutomationRun, error) {
	return m.store.ListAutomationRuns(ctx, automationID, limit)
}

// GetRunDetail returns one run with all persisted pipeline steps.
func (m *Manager) GetRunDetail(ctx context.Context, runID string) (RunDetail, error) {
	r, err := m.store.GetAutomationRun(ctx, runID)
	if err != nil {
		return RunDetail{}, err
	}
	steps, err := m.store.ListAutomationSteps(ctx, runID)
	if err != nil {
		return RunDetail{}, err
	}
	return RunDetail{Run: r, Steps: steps}, nil
}

// ListGrants returns active and candidate permission grants for automationID.
func (m *Manager) ListGrants(ctx context.Context, automationID string) ([]store.AutomationGrant, error) {
	return m.store.ListAutomationGrants(ctx, automationID)
}

// PromoteGrant promotes a candidate grant to active status.
func (m *Manager) PromoteGrant(ctx context.Context, automationID, grantID string) error {
	if err := m.store.PromoteAutomationGrant(ctx, automationID, grantID); err != nil {
		return err
	}
	m.publishAutomationEvent("automation.updated", automationID, map[string]any{"grant_promoted": grantID})
	return nil
}

// DeleteGrant removes a grant from automationID.
func (m *Manager) DeleteGrant(ctx context.Context, automationID, grantID string) error {
	if err := m.store.DeleteAutomationGrant(ctx, automationID, grantID); err != nil {
		return err
	}
	m.publishAutomationEvent("automation.updated", automationID, map[string]any{"grant_deleted": grantID})
	return nil
}

// RotateWebhookSecret increments webhook_secret_gen and returns the new derived secret.
func (m *Manager) RotateWebhookSecret(ctx context.Context, id string) (string, int, error) {
	gen, err := m.store.IncrementWebhookSecretGen(ctx, id)
	if err != nil {
		return "", 0, err
	}
	return m.auth.deriveSecret(id, gen), gen, nil
}

// DeriveWebhookSecret returns the current HMAC secret for automation id.
func (m *Manager) DeriveWebhookSecret(ctx context.Context, id string) (string, error) {
	a, err := m.store.GetAutomation(ctx, id)
	if err != nil {
		return "", err
	}
	return m.auth.deriveSecret(a.ID, a.WebhookSecretGen), nil
}

// HandleWebhook authenticates an incoming HMAC webhook request and enqueues a run.
func (m *Manager) HandleWebhook(ctx context.Context, req WebhookRequest) (WebhookResult, error) {
	if !isValidWebhookSlug(req.Slug) {
		return WebhookResult{}, ErrWebhookAuth
	}
	if len(req.Body) > MaxWebhookPayloadBytes {
		return WebhookResult{}, fmt.Errorf("%w: webhook body exceeds %d bytes", ErrInvalidAutomation, MaxWebhookPayloadBytes)
	}
	a, err := m.store.GetAutomationByWebhookSlug(ctx, req.Slug)
	if err != nil || !a.Enabled {
		return WebhookResult{}, ErrWebhookAuth
	}
	if err := m.auth.verifyAndCharge(req.Slug, a.ID, a.WebhookSecretGen, req.Timestamp, req.Signature, req.Body); err != nil {
		return WebhookResult{}, err
	}

	var cfg WebhookTriggerConfig
	_ = json.Unmarshal([]byte(a.TriggerConfigJSON), &cfg)
	if strings.TrimSpace(cfg.FilterExpr) != "" {
		prog, cErr := CompileFilterExpr(cfg.FilterExpr)
		if cErr == nil {
			matched, eErr := EvalFilterExpr(prog, EventEnv{
				Timestamp:      m.nowFn().UTC().Format(time.RFC3339),
				TriggerKind:    string(store.TriggerWebhook),
				AutomationID:   a.ID,
				WorkspacePath:  a.WorkspacePath,
				WebhookPath:    "/v1/agent/webhooks/" + req.Slug,
				WebhookBody:    string(req.Body),
				WebhookHeaders: req.Headers,
			})
			if eErr != nil || !matched {
				return WebhookResult{AutomationID: a.ID, Status: "filtered"}, nil //nolint:nilerr // eval error filters event safely without failing webhook delivery.
			}
		}
	}

	payload, _ := json.Marshal(map[string]any{
		"slug": req.Slug,
		"body": string(req.Body),
	})
	run, err := m.store.EnqueueEventRunTx(ctx, a.ID, "webhook", nil, string(payload))
	if err != nil {
		if errors.Is(err, store.ErrAutomationRateLimited) {
			return WebhookResult{}, ErrWebhookRateLimited
		}
		return WebhookResult{}, err
	}
	m.publishAutomationEvent("automation.run.updated", a.ID, map[string]any{"run_id": run.ID, "status": string(run.Status)})
	m.pokeWorker()
	return WebhookResult{AutomationID: a.ID, RunID: run.ID, Status: string(run.Status)}, nil
}

// StartDryRun opens an interactive ask-mode session to harvest permissions for automation id.
func (m *Manager) StartDryRun(ctx context.Context, id string) (DryRunStartResult, error) {
	a, err := m.store.GetAutomation(ctx, id)
	if err != nil {
		return DryRunStartResult{}, err
	}
	if m.loop == nil {
		return DryRunStartResult{}, errors.New("automation: loop manager unavailable")
	}
	if a.WorkspacePath != "" && m.loop.IsWorkspaceBusy(ctx, a.WorkspacePath) {
		return DryRunStartResult{}, ErrWorkspaceBusy
	}
	run, err := m.store.EnqueueEventRunTx(ctx, a.ID, "dry_run", nil, `{"trigger_kind":"dry_run"}`)
	if err != nil {
		return DryRunStartResult{}, err
	}
	sess, err := m.store.CreateSession(ctx, store.Session{
		Title:         fmt.Sprintf("[Dry-Run] %s", truncateRunes(a.Name, 36)),
		Origin:        store.SessionOriginAutomation,
		WorkspacePath: a.WorkspacePath,
		ApprovalMode:  config.ModeAsk,
		ModelID:       a.ModelID,
	})
	if err != nil {
		_, _ = m.store.FinalizeAutomationRun(ctx, run.ID, store.AutoRunFailed, "Failed to create dry-run session", nil, nil)
		return DryRunStartResult{}, err
	}
	_ = m.store.SetAutomationRunSession(ctx, run.ID, &sess.ID, nil)

	if strings.TrimSpace(a.GraphSpecJSON) != "" {
		return m.startGraphDryRun(ctx, a, run, sess)
	}
	return m.startTurnDryRun(ctx, a, run, sess)
}

func (m *Manager) startTurnDryRun(ctx context.Context, a store.Automation, run store.AutomationRun, sess store.Session) (DryRunStartResult, error) {
	info, err := m.loop.StartDryRunTurn(ctx, sess.ID, a.Prompt, func(res loop.AutomationTurnResult, harvested []loop.HarvestedGrantCandidate) {
		m.finalizeTurnDryRun(a.ID, run.ID, sess.ID, res, harvested)
	})
	if err != nil {
		_, _ = m.store.FinalizeAutomationRun(ctx, run.ID, store.AutoRunFailed, err.Error(), nil, nil)
		return DryRunStartResult{}, err
	}
	return DryRunStartResult{
		AutomationID: a.ID,
		RunID:        run.ID,
		SessionID:    sess.ID,
		TurnID:       info.TurnID,
	}, nil
}

func (m *Manager) finalizeTurnDryRun(autoID, runID, sessID string, res loop.AutomationTurnResult, harvested []loop.HarvestedGrantCandidate) {
	bgCtx := context.Background()
	for _, g := range harvested {
		status := "candidate"
		from := "dry_run_once"
		if g.Source == "approved_session" && !isSecretGrantCandidate(g.ToolName, g.Pattern) {
			status = "active"
			from = "dry_run_session"
		} else if g.Source == "approved_session" {
			from = "dry_run_session"
		}
		_, _ = m.store.UpsertAutomationGrant(bgCtx, store.AutomationGrant{
			AutomationID:  autoID,
			Pattern:       g.Pattern,
			ToolName:      g.ToolName,
			BlastRadius:   g.BlastRadius,
			Status:        status,
			HarvestedFrom: from,
		})
	}
	finalStatus := store.AutoRunCompleted
	if res.ErrorCode != "" {
		finalStatus = store.AutoRunFailed
	}
	_, _ = m.store.FinalizeAutomationRun(bgCtx, runID, finalStatus, truncateRunes(res.AssistantText, notifyMaxRunes), nil, nil)
	m.publishAutomationEvent("automation.dry_run.completed", autoID, map[string]any{
		"run_id":          runID,
		"session_id":      sessID,
		"harvested_count": len(harvested),
	})
	m.publishAutomationEvent("automation.updated", autoID, map[string]any{"dry_run_completed": runID})
}

// HandleManageAutomation implements the post-prefix manage_automation tool callback.
// Scoped strictly to workspacePath; never enables or executes automations.
func (m *Manager) HandleManageAutomation(ctx context.Context, _, workspacePath string, rawArgs json.RawMessage) (json.RawMessage, error) {
	var args struct {
		Action       string     `json:"action"`
		AutomationID string     `json:"automation_id"`
		Draft        DraftInput `json:"draft"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("manage_automation: invalid args: %w", err)
	}
	args.Draft.WorkspacePath = workspacePath
	switch strings.ToLower(strings.TrimSpace(args.Action)) {
	case "validate":
		return json.Marshal(m.Validate(args.Draft))
	case "create":
		created, err := m.Create(ctx, args.Draft)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"automation": created})
	case "update_draft":
		return m.handleManageUpdateDraft(ctx, workspacePath, args.AutomationID, args.Draft)
	case "list":
		items, err := m.List(ctx, workspacePath)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"automations": items})
	case "get":
		return m.handleManageGet(ctx, workspacePath, args.AutomationID)
	default:
		return nil, fmt.Errorf("manage_automation: unsupported action %q", args.Action)
	}
}

func (m *Manager) handleManageUpdateDraft(ctx context.Context, workspacePath, id string, draft DraftInput) (json.RawMessage, error) {
	if strings.TrimSpace(id) == "" {
		return nil, errors.New("manage_automation: automation_id is required for update_draft")
	}
	existing, err := m.store.GetAutomation(ctx, id)
	if err != nil {
		return nil, err
	}
	if existing.WorkspacePath != workspacePath {
		return nil, ErrWorkspaceScopeMismatch
	}
	if existing.Enabled {
		return nil, ErrEnabledEditForbidden
	}
	res, _ := ValidateDraft(draft, m.realHomeDir, m.settings.Get().Locked.ToolRules, m.softNofile, m.nowFn().UTC())
	if !res.Valid {
		return nil, fmt.Errorf("%w: %s", ErrInvalidAutomation, strings.Join(res.Errors, "; "))
	}
	updated, _, err := m.Update(ctx, existing.ID, draftToPatch(draft))
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"automation": updated})
}

func (m *Manager) handleManageGet(ctx context.Context, workspacePath, id string) (json.RawMessage, error) {
	if strings.TrimSpace(id) == "" {
		return nil, errors.New("manage_automation: automation_id is required for get")
	}
	detail, err := m.GetDetail(ctx, id)
	if err != nil {
		return nil, err
	}
	if detail.Automation.WorkspacePath != workspacePath {
		return nil, ErrWorkspaceScopeMismatch
	}
	return json.Marshal(detail)
}

func draftToPatch(d DraftInput) store.AutomationPatch {
	p := store.AutomationPatch{}
	if strings.TrimSpace(d.Name) != "" {
		v := strings.TrimSpace(d.Name)
		p.Name = &v
	}
	if strings.TrimSpace(d.Description) != "" {
		v := strings.TrimSpace(d.Description)
		p.Description = &v
	}
	if strings.TrimSpace(d.TriggerType) != "" {
		v := store.AutomationTriggerType(strings.ToLower(strings.TrimSpace(d.TriggerType)))
		p.TriggerType = &v
	}
	if len(d.TriggerConfig) > 0 {
		v := string(d.TriggerConfig)
		p.TriggerConfigJSON = &v
	}
	if d.Prompt != "" {
		v := d.Prompt
		p.Prompt = &v
	}
	if hasRawJSON(d.GraphSpec) {
		v := canonicalGraphSpecFromRaw(d.GraphSpec)
		p.GraphSpecJSON = &v
	}
	if d.PreflightScript != "" {
		v := d.PreflightScript
		p.PreflightScript = &v
	}
	if d.SecretBindings != nil {
		v := marshalSecretBindings(d.SecretBindings)
		p.SecretBindingsJSON = &v
	}
	p.MaxSteps = &d.MaxSteps
	p.MaxTokensIn = &d.MaxTokensIn
	p.MaxTokensOut = &d.MaxTokensOut
	p.MaxAttempts = &d.MaxAttempts
	return p
}

func (m *Manager) startGraphDryRun(ctx context.Context, a store.Automation, run store.AutomationRun, sess store.Session) (DryRunStartResult, error) {
	if a.PolicyMode == config.ModeReadOnly {
		ro := config.ModeReadOnly
		_, _ = m.store.UpdateSession(ctx, sess.ID, store.SessionPatch{ApprovalMode: &ro})
	}
	nodes, _, err := store.ParseAndValidateAutomationGraphSpec(a.GraphSpecJSON)
	if err != nil {
		_, _ = m.store.FinalizeAutomationRun(ctx, run.ID, store.AutoRunFailed, err.Error(), nil, nil)
		return DryRunStartResult{}, fmt.Errorf("%w: %s", ErrInvalidAutomation, err.Error())
	}
	grants := m.loadActiveSessionAllowRules(ctx, a.ID)
	bound := parseBoundSecretsJSON(a.SecretBindingsJSON)
	m.wg.Go(func() {
		bgCtx := context.Background()
		res, execErr := m.loop.ExecuteGraph(bgCtx, loop.GraphRunConfig{
			SessionID:      sess.ID,
			AutomationID:   a.ID,
			TriggerContext: a.Prompt,
			Nodes:          nodes,
			MaxSteps:       a.MaxSteps,
			MaxTokensIn:    a.MaxTokensIn,
			MaxTokensOut:   a.MaxTokensOut,
			Grants:         grants,
			BoundSecrets:   bound,
		})
		finalStatus := store.AutoRunCompleted
		summary := res.Summary
		if execErr != nil {
			finalStatus = store.AutoRunFailed
			summary = execErr.Error()
		} else if !res.AllSucceeded {
			finalStatus = store.AutoRunFailed
		}
		_, _ = m.store.FinalizeAutomationRun(bgCtx, run.ID, finalStatus, truncateRunes(summary, notifyMaxRunes), nil, nil)
		m.publishAutomationEvent("automation.dry_run.completed", a.ID, map[string]any{
			"run_id":          run.ID,
			"session_id":      sess.ID,
			"harvested_count": 0,
		})
		m.publishAutomationEvent("automation.updated", a.ID, map[string]any{"dry_run_completed": run.ID})
	})
	return DryRunStartResult{
		AutomationID: a.ID,
		RunID:        run.ID,
		SessionID:    sess.ID,
		TurnID:       "graph_" + run.ID,
	}, nil
}

func (m *Manager) handleFSWatchFire(automationID string, env EventEnv) {
	payload, _ := json.Marshal(env)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	run, err := m.store.EnqueueEventRunTx(ctx, automationID, "fs_watch", nil, string(payload))
	if err != nil {
		if !errors.Is(err, store.ErrAutomationRateLimited) && !errors.Is(err, store.ErrDuplicateTrigger) {
			m.logger.Warn("automation: enqueue fs_watch run failed", "automation_id", automationID, "err", err)
		}
		return
	}
	m.publishAutomationEvent("automation.run.updated", automationID, map[string]any{"run_id": run.ID, "status": string(run.Status)})
	m.pokeWorker()
}

func (m *Manager) publishAutomationEvent(evType, automationID string, extra map[string]any) {
	if m.hub == nil {
		return
	}
	fields := map[string]any{"type": evType, "automation_id": automationID}
	maps.Copy(fields, extra)
	raw, _ := json.Marshal(fields)
	m.hub.PublishGlobal(loop.Event{
		Type:      evType,
		Payload:   raw,
		Timestamp: m.nowFn().UTC(),
	})
}
