package automation

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/store"
)

const workerPollInterval = 2 * time.Second

// effectiveMaxAttempts returns the automation's retry budget, defaulting to 2
// when unset (0). The claim filter uses the persisted max_attempts column,
// so this mirrors the DB default for the worker-side gate.
func effectiveMaxAttempts(auto store.Automation) int {
	if auto.MaxAttempts <= 0 {
		return 2
	}
	return auto.MaxAttempts
}

// retryBackoff returns the delay before retry attempt `attempt` (1-based,
// the attempt that just failed): 30s, 60s, 120s, … capped at 5m.
func retryBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	return min(30*time.Second<<(attempt-1), 5*time.Minute)
}

func (m *Manager) pokeWorker() {
	select {
	case m.pokeCh <- struct{}{}:
	default:
	}
}

func (m *Manager) runWorkerLoop(ctx context.Context) {
	ticker := time.NewTicker(workerPollInterval)
	defer ticker.Stop()

	// Immediate boot drain tick.
	m.drainQueue(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.drainQueue(ctx)
		case <-m.pokeCh:
			m.drainQueue(ctx)
		}
	}
}

func (m *Manager) maxConcurrency() int {
	if m.settings == nil {
		return 1
	}
	n := m.settings.Get().Ergonomic.MaxConcurrentAutomations
	if n < 1 {
		return 1
	}
	if n > 8 {
		return 8
	}
	return n
}

func (m *Manager) drainQueue(ctx context.Context) {
	for ctx.Err() == nil {
		// Interactive turns always take priority over background automations.
		if m.loop != nil && m.loop.HasInteractiveActiveRun() {
			return
		}
		m.mu.Lock()
		active := m.activeWorkers
		limit := m.maxConcurrency()
		if active >= limit || m.stopping {
			m.mu.Unlock()
			return
		}
		m.mu.Unlock()

		allowBattery := !m.lowPower.Load()
		run, auto, found, err := m.store.ClaimNextQueuedRunTx(ctx, m.collectBusyWorkspaces(ctx), allowBattery)
		if err != nil {
			m.logger.Warn("automation: claim queued run failed", "err", err)
			return
		}
		if !found {
			return
		}
		m.spawnWorker(ctx, run, auto)
	}
}

func (m *Manager) collectBusyWorkspaces(ctx context.Context) []string {
	autos, err := m.store.ListAutomations(ctx, "")
	if err != nil || m.loop == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var busy []string
	for _, a := range autos {
		if a.WorkspacePath == "" {
			continue
		}
		if _, ok := seen[a.WorkspacePath]; ok {
			continue
		}
		seen[a.WorkspacePath] = struct{}{}
		if m.loop.IsWorkspaceBusy(ctx, a.WorkspacePath) {
			busy = append(busy, a.WorkspacePath)
		}
	}
	return busy
}

func (m *Manager) spawnWorker(parentCtx context.Context, run store.AutomationRun, auto store.Automation) {
	runCtx, cancel := context.WithCancel(parentCtx)
	m.mu.Lock()
	m.activeWorkers++
	m.activeCancels[run.ID] = cancel
	m.mu.Unlock()

	m.publishAutomationEvent("automation.run.updated", auto.ID, map[string]any{
		"run_id": run.ID,
		"status": string(store.AutoRunRunning),
	})

	m.wg.Go(func() {
		defer func() {
			cancel()
			m.mu.Lock()
			delete(m.activeCancels, run.ID)
			if m.activeWorkers > 0 {
				m.activeWorkers--
			}
			m.mu.Unlock()
			m.pokeWorker()
		}()

		if m.watcher != nil && auto.WorkspacePath != "" {
			release := m.watcher.SuppressWorkspace(auto.WorkspacePath)
			defer release()
		}

		out := m.executeRunPipeline(runCtx, run, auto)
		if out.retryable && run.Attempt < effectiveMaxAttempts(auto) {
			delay := retryBackoff(run.Attempt)
			if err := m.store.RequeueAutomationRun(context.Background(), run.ID, m.nowFn().UnixMilli()+delay.Milliseconds()); err == nil {
				m.publishAutomationEvent("automation.run.updated", auto.ID, map[string]any{
					"run_id": run.ID, "status": string(store.AutoRunQueued), "retry_in_ms": delay.Milliseconds(),
				})
				m.pokeWorker()
				return
			}
			// Requeue failed: fall through to terminal finalize below.
		}
		var errCodePtr, errTextPtr *string
		if out.errCode != "" {
			c := out.errCode
			errCodePtr = &c
		}
		if out.errText != "" {
			t := out.errText
			errTextPtr = &t
		}
		consecFails, _ := m.store.FinalizeAutomationRun(context.Background(), run.ID, out.status, out.summary, errCodePtr, errTextPtr)
		if out.status == store.AutoRunFailed && consecFails >= AutoPauseFailureThreshold {
			reason := "Auto-paused after 3 consecutive failures"
			if _, err := m.store.AutoPauseAutomation(context.Background(), auto.ID, reason); err == nil {
				if m.watcher != nil {
					m.watcher.unregister(auto.ID)
				}
				m.publishAutomationEvent("automation.updated", auto.ID, map[string]any{
					"enabled":            false,
					"auto_paused_reason": reason,
				})
			}
		}
		m.pruneHistory(context.Background(), auto.ID)
		m.publishAutomationEvent("automation.run.updated", auto.ID, map[string]any{
			"run_id":  run.ID,
			"status":  string(out.status),
			"summary": out.summary,
		})
	})
}

func (m *Manager) pruneHistory(ctx context.Context, automationID string) {
	prunedSessions, err := m.store.PruneAutomationHistory(ctx, automationID)
	if err != nil {
		return
	}
	for _, sid := range prunedSessions {
		if m.loop != nil {
			m.loop.DropSession(sid)
		}
		_ = os.RemoveAll(filepath.Join(m.dataDir, "scratch", sid))
	}
}
