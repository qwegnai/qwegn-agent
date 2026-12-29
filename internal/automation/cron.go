package automation

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/qwegnai/qwegn-agent/internal/store"
)

const schedulerTickInterval = 20 * time.Second

func (m *Manager) runSchedulerLoop(ctx context.Context) {
	ticker := time.NewTicker(schedulerTickInterval)
	defer ticker.Stop()

	m.tickScheduler(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.tickScheduler(ctx)
		case <-m.wakeCh:
			m.tickScheduler(ctx)
		}
	}
}

func (m *Manager) tickScheduler(ctx context.Context) {
	now := m.nowFn().UTC()
	nowMS := now.UnixMilli()
	jobs, err := m.store.ListDueSchedulerJobs(ctx, nowMS)
	if err != nil {
		m.logger.Warn("automation: list due scheduler jobs failed", "err", err)
		return
	}
	for _, sj := range jobs {
		if ctx.Err() != nil {
			return
		}
		m.processDueSchedulerJob(ctx, sj, now)
	}
}

func (m *Manager) processDueSchedulerJob(ctx context.Context, sj store.SchedulerJob, now time.Time) {
	auto, err := m.store.GetAutomation(ctx, sj.AutomationID)
	if err != nil || !auto.Enabled || sj.NextRunAtMS == nil {
		return
	}
	scheduledMS := *sj.NextRunAtMS
	nextMS, nextState, ok := computeNextFireMS(auto.TriggerType, sj, now)
	if !ok {
		_ = m.store.AdvanceSchedulerOnly(ctx, sj.AutomationID, scheduledMS, nil, "paused", false, "")
		return
	}

	graceMS := sj.GraceMS
	misfired := graceMS > 0 && now.UnixMilli()-scheduledMS > graceMS
	if misfired && sj.MisfirePolicy == "skip" {
		_ = m.store.AdvanceSchedulerOnly(ctx, sj.AutomationID, scheduledMS, nextMS, nextState, true, "Skipped due to misfire grace window expiration")
		return
	}

	payload, _ := json.Marshal(map[string]any{
		"trigger_kind":    string(auto.TriggerType),
		"scheduled_at_ms": scheduledMS,
		"misfired":        misfired,
		"timestamp":       now.Format(time.RFC3339),
	})
	run, err := m.store.EnqueueScheduledRunTx(ctx, auto.ID, scheduledMS, nextMS, nextState, string(payload))
	if err != nil {
		if !errors.Is(err, store.ErrDuplicateTrigger) {
			m.logger.Warn("automation: enqueue scheduled run failed", "automation_id", auto.ID, "err", err)
		}
		return
	}
	m.publishAutomationEvent("automation.run.updated", auto.ID, map[string]any{
		"run_id": run.ID,
		"status": string(run.Status),
	})
	m.pokeWorker()
}

func computeNextFireMS(triggerType store.AutomationTriggerType, sj store.SchedulerJob, after time.Time) (*int64, string, bool) {
	switch triggerType {
	case store.TriggerCron:
		loc, err := time.LoadLocation(sj.Timezone)
		if err != nil {
			loc = time.UTC
		}
		sched, err := cron.ParseStandard(sj.ScheduleSpec)
		if err != nil {
			return nil, "paused", false
		}
		next := sched.Next(after.In(loc)).UTC().UnixMilli()
		return &next, "active", true
	case store.TriggerInterval:
		dur, err := time.ParseDuration(sj.ScheduleSpec)
		if err != nil || dur < minIntervalDuration {
			return nil, "paused", false
		}
		// Anchor on the last scheduled fire (wall clock), not on `after`,
		// so sleep/wake drift does not accumulate. Missed intervals
		// coalesce into a single next fire.
		base := after.UTC()
		if sj.LastScheduledMS != nil {
			base = time.UnixMilli(*sj.LastScheduledMS).UTC()
		}
		next := base.Add(dur)
		for !next.After(after.UTC()) {
			next = next.Add(dur)
		}
		nextMS := next.UnixMilli()
		return &nextMS, "active", true
	case store.TriggerOneshot:
		return nil, "completed", true
	default:
		return nil, "paused", false
	}
}
