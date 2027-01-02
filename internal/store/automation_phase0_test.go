package store_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestPhase0BudgetsRoundTripAndRequeue(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "data"), store.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if ver, err := st.QuickCheck(t.Context()); err != nil || ver != store.CurrentSchemaVersion {
		t.Fatalf("QuickCheck = (%d, %v), want %d", ver, err, store.CurrentSchemaVersion)
	}

	created, err := st.CreateAutomation(t.Context(), store.Automation{
		Name:              "Budgeted",
		WorkspacePath:     "/tmp/ws-budget",
		TriggerType:       store.TriggerCron,
		TriggerConfigJSON: `{"schedule":"0 9 * * *","timezone":"UTC"}`,
		Prompt:            "Check",
		PolicyMode:        config.ModeSandboxAuto,
		MaxSteps:          5,
		MaxTokensIn:       1000,
		MaxTokensOut:      500,
		MaxAttempts:       3,
	}, nil)
	if err != nil {
		t.Fatalf("CreateAutomation: %v", err)
	}
	got, err := st.GetAutomation(t.Context(), created.ID)
	if err != nil || got.MaxSteps != 5 || got.MaxTokensIn != 1000 || got.MaxTokensOut != 500 || got.MaxAttempts != 3 {
		t.Fatalf("budget roundtrip failed: %+v err=%v", got, err)
	}

	// Budget edits are executable fields: they recompute the hash and disarm.
	nextMS := now.Add(time.Hour).UnixMilli()
	if _, err := st.EnableAutomation(t.Context(), created.ID, created.SpecSHA256, &nextMS); err != nil {
		t.Fatalf("EnableAutomation: %v", err)
	}
	newSteps := 7
	updated, disarmed, err := st.UpdateAutomation(t.Context(), created.ID, store.AutomationPatch{MaxSteps: &newSteps}, nil)
	if err != nil || !disarmed || updated.Enabled || updated.MaxSteps != 7 {
		t.Fatalf("budget update should disarm: updated=%+v disarmed=%v err=%v", updated, disarmed, err)
	}
	_ = updated

	// Enqueue a scheduled run, claim it, then requeue for retry.
	scheduledMS := now.Add(2 * time.Hour).UnixMilli()
	nextMS2 := scheduledMS + 3600*1000
	run, err := st.EnqueueScheduledRunTx(t.Context(), created.ID, scheduledMS, &nextMS2, "active", "{}")
	if err != nil {
		t.Fatalf("EnqueueScheduledRunTx: %v", err)
	}
	claimed, _, found, err := st.ClaimNextQueuedRunTx(t.Context(), nil, true)
	if err != nil || !found || claimed.ID != run.ID || claimed.Attempt != 1 {
		t.Fatalf("claim: found=%v attempt=%d err=%v", found, claimed.Attempt, err)
	}
	futureMS := now.Add(10 * time.Minute).UnixMilli()
	if err := st.RequeueAutomationRun(t.Context(), run.ID, futureMS); err != nil {
		t.Fatalf("RequeueAutomationRun: %v", err)
	}
	// Backoff not yet elapsed: claim must not pick it up.
	if _, _, found, err := st.ClaimNextQueuedRunTx(t.Context(), nil, true); err != nil || found {
		t.Fatalf("claim during backoff: found=%v err=%v, want not found", found, err)
	}
	// After the backoff window (advance clock by claiming with a later time is
	// impossible via the public API, so verify persisted state instead).
	gotRun, err := st.GetAutomationRun(t.Context(), run.ID)
	if err != nil || gotRun.Status != store.AutoRunQueued || gotRun.StartedAt != nil || gotRun.NextAttemptAtMS == nil || *gotRun.NextAttemptAtMS != futureMS {
		t.Fatalf("requeued run state wrong: %+v err=%v", gotRun, err)
	}
}
