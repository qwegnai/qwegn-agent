package store_test

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestAutomationsStoreLifecycleAndGuards(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "data"), store.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ver, err := st.QuickCheck(t.Context())
	if err != nil || ver != store.CurrentSchemaVersion {
		t.Fatalf("QuickCheck = (%d, %v), want (%d, nil)", ver, err, store.CurrentSchemaVersion)
	}

	nextMS := now.Add(time.Hour).UnixMilli()
	created, err := st.CreateAutomation(t.Context(), store.Automation{
		Name:              "Daily PR Triage",
		WorkspacePath:     "/tmp/ws1",
		TriggerType:       store.TriggerCron,
		TriggerConfigJSON: `{"schedule":"0 9 * * *","timezone":"UTC"}`,
		Prompt:            "Check PRs",
		PolicyMode:        config.ModeSandboxAuto,
		RetentionRuns:     1,
		MaxRunsPerHour:    2,
	}, &store.SchedulerJob{
		Timezone:     "UTC",
		ScheduleSpec: "0 9 * * *",
		GraceMS:      900000,
	})
	if err != nil {
		t.Fatalf("CreateAutomation: %v", err)
	}
	if created.Enabled || created.SpecSHA256 == "" {
		t.Fatalf("expected disabled automation with spec hash, got %+v", created)
	}

	// TOCTOU guard rejects wrong or empty expected_spec_sha256.
	if _, err := st.EnableAutomation(t.Context(), created.ID, "wrong-hash", &nextMS); !errors.Is(err, store.ErrAutomationSpecChanged) {
		t.Fatalf("expected ErrAutomationSpecChanged, got %v", err)
	}
	enabled, err := st.EnableAutomation(t.Context(), created.ID, created.SpecSHA256, &nextMS)
	if err != nil || !enabled.Enabled {
		t.Fatalf("EnableAutomation failed: (%+v, %v)", enabled, err)
	}

	// Executable edit auto-disables and bumps revision.
	newPrompt := "Check PRs and CI"
	updated, disarmed, err := st.UpdateAutomation(t.Context(), created.ID, store.AutomationPatch{Prompt: &newPrompt}, nil)
	if err != nil || !disarmed || updated.Enabled || updated.Revision != 2 {
		t.Fatalf("UpdateAutomation prompt should disarm: updated=%+v disarmed=%v err=%v", updated, disarmed, err)
	}

	// Re-enable with updated hash and verify scheduled at-most-once occurrence.
	if _, err := st.EnableAutomation(t.Context(), created.ID, updated.SpecSHA256, &nextMS); err != nil {
		t.Fatalf("re-enable: %v", err)
	}
	afterMS := nextMS + 3600*1000
	run1, err := st.EnqueueScheduledRunTx(t.Context(), created.ID, nextMS, &afterMS, "active", "{}")
	if err != nil {
		t.Fatalf("EnqueueScheduledRunTx 1: %v", err)
	}
	if _, err := st.EnqueueScheduledRunTx(t.Context(), created.ID, nextMS, &afterMS, "active", "{}"); !errors.Is(err, store.ErrDuplicateTrigger) {
		t.Fatalf("expected ErrDuplicateTrigger, got %v", err)
	}

	// Workspace exclusion prevents claiming when workspace is busy.
	if _, _, found, err := st.ClaimNextQueuedRunTx(t.Context(), []string{"/tmp/ws1"}, true); err != nil || found {
		t.Fatalf("expected busy workspace skip, got found=%v err=%v", found, err)
	}
	claimed, _, found, err := st.ClaimNextQueuedRunTx(t.Context(), nil, true)
	if err != nil || !found || claimed.ID != run1.ID {
		t.Fatalf("expected claim %s, got (%+v, %v, %v)", run1.ID, claimed, found, err)
	}

	// Blob GC must protect blobs referenced by automation_steps.
	blob, err := st.PutBlob(t.Context(), store.BlobPurposeToolOutput, "text/plain", "preflight.txt", []byte("ok"))
	if err != nil {
		t.Fatalf("PutBlob: %v", err)
	}
	if err := st.UpsertAutomationStep(t.Context(), store.AutomationStep{
		RunID:            run1.ID,
		StepKey:          "preflight",
		Status:           store.AutoStepCompleted,
		OutputBlobSHA256: &blob.SHA256,
	}); err != nil {
		t.Fatalf("UpsertAutomationStep: %v", err)
	}
	swept, err := st.SweepUnreferencedBlobs(t.Context(), now.Add(time.Hour))
	if err != nil || len(swept) != 0 {
		t.Fatalf("expected step blob to survive GC, swept=%v err=%v", swept, err)
	}

	// RecoverOnBoot cancels running runs & fails running steps.
	if err := st.UpsertAutomationStep(t.Context(), store.AutomationStep{
		RunID:   run1.ID,
		StepKey: "agent_turn",
		Status:  store.AutoStepRunning,
	}); err != nil {
		t.Fatalf("UpsertAutomationStep running: %v", err)
	}
	rep, err := st.RecoverOnBoot(t.Context())
	if err != nil || rep.CancelledAutomationRuns != 1 || rep.FailedAutomationSteps != 1 {
		t.Fatalf("RecoverOnBoot = (%+v, %v), want cancelled=1 failedSteps=1", rep, err)
	}

	// Link an automation session to run1, create a newer completed run, and verify pruning + origin filtering.
	autoSess, err := st.CreateSession(t.Context(), store.Session{
		Title:         "Auto Run 1",
		WorkspacePath: "/tmp/ws1",
		Origin:        store.SessionOriginAutomation,
	})
	if err != nil {
		t.Fatalf("CreateSession auto: %v", err)
	}
	if err := st.SetAutomationRunSession(t.Context(), run1.ID, &autoSess.ID, nil); err != nil {
		t.Fatalf("SetAutomationRunSession: %v", err)
	}
	pageDefault, err := st.ListSessions(t.Context(), store.SessionListFilter{})
	if err != nil || len(pageDefault.Sessions) != 0 {
		t.Fatalf("expected automation session hidden by default, got %d err=%v", len(pageDefault.Sessions), err)
	}
	pageAll, err := st.ListSessions(t.Context(), store.SessionListFilter{IncludeAutomations: true})
	if err != nil || len(pageAll.Sessions) != 1 {
		t.Fatalf("expected 1 session with IncludeAutomations, got %d err=%v", len(pageAll.Sessions), err)
	}

	run2, err := st.EnqueueEventRunTx(t.Context(), created.ID, "manual", nil, "{}")
	if err != nil {
		t.Fatalf("EnqueueEventRunTx manual: %v", err)
	}
	if _, err := st.FinalizeAutomationRun(t.Context(), run2.ID, store.AutoRunCompleted, "done", nil, nil); err != nil {
		t.Fatalf("FinalizeAutomationRun: %v", err)
	}
	pruned, err := st.PruneAutomationHistory(t.Context(), created.ID)
	if err != nil || len(pruned) != 1 || pruned[0] != autoSess.ID {
		t.Fatalf("PruneAutomationHistory = (%v, %v), want [%s]", pruned, err, autoSess.ID)
	}

	// Workspace remains referenced by automation even after sessions are deleted.
	if has, err := st.HasActiveAutomationsForWorkspace(t.Context(), "/tmp/ws1"); err != nil || !has {
		t.Fatalf("HasActiveAutomationsForWorkspace = (%v, %v), want true", has, err)
	}

	// Grant promotion & rate limit.
	cand, err := st.UpsertAutomationGrant(t.Context(), store.AutomationGrant{
		AutomationID:  created.ID,
		Pattern:       "shell:gh pr list",
		ToolName:      "run_shell",
		BlastRadius:   "exact simple command",
		Status:        "candidate",
		HarvestedFrom: "dry_run_once",
	})
	if err != nil {
		t.Fatalf("UpsertAutomationGrant: %v", err)
	}
	if err := st.PromoteAutomationGrant(t.Context(), created.ID, cand.ID); err != nil {
		t.Fatalf("PromoteAutomationGrant: %v", err)
	}
	if _, err := st.EnqueueEventRunTx(t.Context(), created.ID, "webhook", nil, "{}"); err != nil {
		t.Fatalf("webhook 1: %v", err)
	}
	if _, err := st.EnqueueEventRunTx(t.Context(), created.ID, "webhook", nil, "{}"); err != nil {
		t.Fatalf("webhook 2: %v", err)
	}
	if _, err := st.EnqueueEventRunTx(t.Context(), created.ID, "webhook", nil, "{}"); !errors.Is(err, store.ErrAutomationRateLimited) {
		t.Fatalf("expected ErrAutomationRateLimited, got %v", err)
	}
}
