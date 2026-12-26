package store_test

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func openTestStore(t *testing.T, opts ...store.Option) *store.Store {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "agent dir?v=1#frag")
	st, err := store.Open(t.Context(), dir, opts...)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", dir, err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestNewIDMonotonicUUIDv7(t *testing.T) {
	t.Parallel()
	prev := ""
	for range 200 {
		id := store.NewID()
		if len(id) != 36 {
			t.Fatalf("expected 36-char UUIDv7, got %q", id)
		}
		if id[14] != '7' {
			t.Fatalf("expected version 7 nibble, got %q", id)
		}
		if !strings.ContainsRune("89ab", rune(id[19])) {
			t.Fatalf("expected RFC 9562 variant nibble, got %q", id)
		}
		if prev != "" && id <= prev {
			t.Fatalf("expected strictly increasing UUIDv7: prev=%q cur=%q", prev, id)
		}
		prev = id
	}
}

func TestOpenPermissionsAndDowngradeGuard(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "space #? dir")
	st, err := store.Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	ver, err := st.QuickCheck(t.Context())
	if err != nil || ver != store.CurrentSchemaVersion {
		t.Fatalf("QuickCheck got ver=%d err=%v", ver, err)
	}
	info, err := os.Stat(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("stat state.db: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected 0600 on state.db, got %o", perm)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// Simulate a future schema version (downgrade guard must fail closed).
	rawURI := (&url.URL{Scheme: "file", Path: filepath.Join(dir, "state.db")}).String()
	rawDB, err := sql.Open("sqlite", rawURI)
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	if _, err := rawDB.ExecContext(t.Context(), "PRAGMA user_version = 99"); err != nil {
		t.Fatalf("bump user_version: %v", err)
	}
	_ = rawDB.Close()

	_, err = store.Open(t.Context(), dir)
	if !errors.Is(err, store.ErrSchemaNewerThanBinary) {
		t.Fatalf("expected ErrSchemaNewerThanBinary, got %v", err)
	}
}

func TestSessionsCRUDPaginationAndImport(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 16, 22, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(time.Second)
		return now
	}
	st := openTestStore(t, store.WithClock(clock))
	ctx := t.Context()

	s1, err := st.CreateSession(ctx, store.Session{Title: "Alpha", WorkspacePath: "/tmp/ws1"})
	if err != nil {
		t.Fatalf("CreateSession s1: %v", err)
	}
	s2, err := st.CreateSession(ctx, store.Session{Title: "Beta", WorkspacePath: "/tmp/ws2"})
	if err != nil {
		t.Fatalf("CreateSession s2: %v", err)
	}
	s3, err := st.CreateSession(ctx, store.Session{Title: "Gamma", WorkspacePath: "/tmp/ws3"})
	if err != nil {
		t.Fatalf("CreateSession s3: %v", err)
	}

	// Paginate 2 then 1.
	page1, err := st.ListSessions(ctx, store.SessionListFilter{Limit: 2})
	if err != nil || len(page1.Sessions) != 2 || page1.NextCursor == "" {
		t.Fatalf("page1 unexpected: len=%d cursor=%q err=%v", len(page1.Sessions), page1.NextCursor, err)
	}
	if page1.Sessions[0].ID != s3.ID || page1.Sessions[1].ID != s2.ID {
		t.Fatalf("unexpected ordering: %s, %s", page1.Sessions[0].ID, page1.Sessions[1].ID)
	}
	page2, err := st.ListSessions(ctx, store.SessionListFilter{Limit: 2, Cursor: page1.NextCursor})
	if err != nil || len(page2.Sessions) != 1 || page2.Sessions[0].ID != s1.ID || page2.NextCursor != "" {
		t.Fatalf("page2 unexpected: %+v err=%v", page2, err)
	}

	// Busy session blocks workspace/archive patch.
	if err := st.UpdateSessionStatus(ctx, s1.ID, store.SessionRunning, store.PauseReasonNone, nil); err != nil {
		t.Fatalf("set running: %v", err)
	}
	archTrue := true
	if _, err := st.UpdateSession(ctx, s1.ID, store.SessionPatch{Archived: &archTrue}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("expected ErrConflict archiving running session, got %v", err)
	}
	if err := st.UpdateSessionStatus(ctx, s1.ID, store.SessionIdle, store.PauseReasonNone, nil); err != nil {
		t.Fatalf("set idle: %v", err)
	}
	updated, err := st.UpdateSession(ctx, s1.ID, store.SessionPatch{Archived: &archTrue})
	if err != nil || updated.Status != store.SessionArchived {
		t.Fatalf("archive failed: %+v err=%v", updated, err)
	}

	// Idempotent ImportChats.
	srcID := "chat-legacy-1"
	txt := "hello from browser"
	impSess := store.Session{ID: "temp-1", Title: "Imported", ImportSourceID: &srcID, ApprovalMode: config.ModeSandboxAuto}
	impMsgs := map[string][]store.Message{
		"temp-1": {{ID: "m1", Role: store.RoleUser}},
	}
	impParts := map[string][]store.MessagePart{
		"m1": {{Kind: store.PartText, TextBody: &txt}},
	}
	res1, err := st.ImportChats(ctx, []store.Session{impSess}, impMsgs, impParts, true)
	if err != nil || len(res1.Imported) != 1 || len(res1.Skipped) != 0 {
		t.Fatalf("first import failed: %+v err=%v", res1, err)
	}
	res2, err := st.ImportChats(ctx, []store.Session{impSess}, impMsgs, impParts, true)
	if err != nil || len(res2.Imported) != 0 || len(res2.Skipped) != 1 {
		t.Fatalf("second import should skip: %+v err=%v", res2, err)
	}
}

func TestToolRunsApprovalsAndBootRecovery(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 16, 23, 0, 0, 0, time.UTC)
	st := openTestStore(t, store.WithClock(func() time.Time { return base }))
	ctx := t.Context()

	sRun, err := st.CreateSession(ctx, store.Session{Title: "Running", Status: store.SessionRunning})
	if err != nil {
		t.Fatalf("create running session: %v", err)
	}
	sPaused, err := st.CreateSession(ctx, store.Session{Title: "Paused", Status: store.SessionPaused, PauseReason: store.PauseReasonMaxSteps})
	if err != nil {
		t.Fatalf("create paused session: %v", err)
	}
	sArch, err := st.CreateSession(ctx, store.Session{Title: "Archived", Status: store.SessionArchived})
	if err != nil {
		t.Fatalf("create archived session: %v", err)
	}

	msg, err := st.AppendMessage(ctx, store.Message{SessionID: sRun.ID, Role: store.RoleAssistant}, nil)
	if err != nil {
		t.Fatalf("append message: %v", err)
	}

	// Duplicate tool_call_id="call_0" across two tool runs must succeed thanks to UUIDv7 PK.
	tr1, err := st.CreateToolRun(ctx, store.ToolRun{
		ToolCallID: "call_0", SessionID: sRun.ID, MessageID: msg.ID,
		ToolName: "run_shell", ArgsJSON: `{"command":"git commit -m x"}`,
		GuardVerdict: store.GuardVerdictConfirm, Status: store.ToolRunPendingApproval,
	})
	if err != nil {
		t.Fatalf("create tr1: %v", err)
	}
	tr2, err := st.CreateToolRun(ctx, store.ToolRun{
		ToolCallID: "call_0", SessionID: sRun.ID, MessageID: msg.ID,
		ToolName: "run_shell", ArgsJSON: `{"command":"go test ./..."}`,
		GuardVerdict: store.GuardVerdictAllow, Status: store.ToolRunRunning,
	})
	if err != nil {
		t.Fatalf("create tr2: %v", err)
	}
	if tr1.ID == tr2.ID {
		t.Fatalf("expected distinct UUIDv7 IDs")
	}

	// Approval expiry vs human decision atomic arbiter.
	ap1, err := st.CreateApproval(ctx, store.Approval{
		SessionID: sRun.ID, ToolRunID: tr1.ID,
		RiskSummary: "Mutates git history", ExpiresAt: base.Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("create approval: %v", err)
	}
	resolved, err := st.ResolveApproval(ctx, ap1.ID, store.ApprovalApprovedOnce, base.Add(time.Minute))
	if err != nil || resolved.Decision != store.ApprovalApprovedOnce {
		t.Fatalf("resolve approval: %+v err=%v", resolved, err)
	}
	if _, err := st.ResolveApproval(ctx, ap1.ID, store.ApprovalDenied, base.Add(2*time.Minute)); !errors.Is(err, store.ErrApprovalAlreadyResolved) {
		t.Fatalf("expected ErrApprovalAlreadyResolved, got %v", err)
	}

	// Pending approval left behind for boot recovery.
	tr3, err := st.CreateToolRun(ctx, store.ToolRun{
		ToolCallID: "call_1", SessionID: sRun.ID, MessageID: msg.ID,
		ToolName: "run_shell", ArgsJSON: `{"command":"rm foo"}`,
		GuardVerdict: store.GuardVerdictConfirm, Status: store.ToolRunPendingApproval,
	})
	if err != nil {
		t.Fatalf("create tr3: %v", err)
	}
	ap2, err := st.CreateApproval(ctx, store.Approval{
		SessionID: sRun.ID, ToolRunID: tr3.ID,
		RiskSummary: "Deletes file", ExpiresAt: base.Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("create ap2: %v", err)
	}

	// Boot crash recovery must cancel running/pending tool runs, expire pending approvals,
	// reset running session with interrupted_on_restart=true, and preserve paused/archived.
	rep, err := st.RecoverOnBoot(ctx)
	if err != nil {
		t.Fatalf("RecoverOnBoot: %v", err)
	}
	if rep.CancelledToolRuns != 3 || rep.ExpiredApprovals != 1 || rep.ResetSessions != 1 {
		t.Fatalf("unexpected recovery report: %+v", rep)
	}
	gotRun, _ := st.GetSession(ctx, sRun.ID)
	if gotRun.Status != store.SessionIdle || !gotRun.InterruptedOnRestart {
		t.Fatalf("running session not reset cleanly: %+v", gotRun)
	}
	gotPaused, _ := st.GetSession(ctx, sPaused.ID)
	if gotPaused.Status != store.SessionPaused || gotPaused.PauseReason != store.PauseReasonMaxSteps {
		t.Fatalf("paused session clobbered: %+v", gotPaused)
	}
	gotArch, _ := st.GetSession(ctx, sArch.ID)
	if gotArch.Status != store.SessionArchived {
		t.Fatalf("archived session clobbered: %+v", gotArch)
	}
	gotAP2, _ := st.GetApprovalView(ctx, ap2.ID)
	if gotAP2.Decision != store.ApprovalExpired {
		t.Fatalf("ap2 not expired: %+v", gotAP2)
	}
}

func TestBlobsGlobalDedupRangeAndSweepGC(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 16, 22, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	st := openTestStore(t, store.WithClock(func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}))
	ctx := t.Context()

	s1, err := st.CreateSession(ctx, store.Session{Title: "S1"})
	if err != nil {
		t.Fatalf("create s1: %v", err)
	}
	s2, err := st.CreateSession(ctx, store.Session{Title: "S2"})
	if err != nil {
		t.Fatalf("create s2: %v", err)
	}

	payload := []byte("0123456789abcdef")
	b, err := st.PutBlob(ctx, store.BlobPurposeToolOutput, "text/plain; charset=utf-8", "out.txt", payload)
	if err != nil {
		t.Fatalf("PutBlob: %v", err)
	}

	// Range slice check.
	meta, slice, err := st.GetBlobRange(ctx, b.SHA256, 4, 6)
	if err != nil || meta.Bytes != 16 || string(slice) != "456789" {
		t.Fatalf("GetBlobRange got meta=%+v slice=%q err=%v", meta, string(slice), err)
	}

	// Reference blob from BOTH s1 and s2.
	m1, _ := st.AppendMessage(ctx, store.Message{SessionID: s1.ID, Role: store.RoleUser}, []store.MessagePart{{Kind: store.PartBlob, BlobID: &b.SHA256}})
	m2, _ := st.AppendMessage(ctx, store.Message{SessionID: s2.ID, Role: store.RoleUser}, []store.MessagePart{{Kind: store.PartBlob, BlobID: &b.SHA256}})
	_ = m1
	_ = m2

	owned, err := st.BlobOwnedBySession(ctx, s1.ID, b.SHA256)
	if err != nil || !owned {
		t.Fatalf("expected s1 to own blob: owned=%v err=%v", owned, err)
	}

	// Deleting s1 must NOT delete shared blob still referenced by s2!
	if res, err := st.DeleteSession(ctx, s1.ID); err != nil {
		t.Fatalf("delete s1: %v", err)
	} else if res.SessionID != s1.ID {
		t.Fatalf("delete s1 unexpected result: %+v", res)
	}
	mu.Lock()
	now = now.Add(5 * time.Minute)
	mu.Unlock()
	swept, err := st.SweepUnreferencedBlobs(ctx, now.Add(-time.Minute))
	if err != nil || len(swept) != 0 {
		t.Fatalf("shared blob must survive s1 delete: swept=%v err=%v", swept, err)
	}

	// Delete s2, then re-insert same blob content BEFORE sweep: ON CONFLICT refreshes created_at!
	if _, err := st.DeleteSession(ctx, s2.ID); err != nil {
		t.Fatalf("delete s2: %v", err)
	}
	if _, err := st.PutBlob(ctx, store.BlobPurposeToolOutput, "text/plain", "out.txt", payload); err != nil {
		t.Fatalf("re-PutBlob: %v", err)
	}
	// Grace cutoff = now - 60s; refreshed created_at == now so it MUST survive!
	swept, err = st.SweepUnreferencedBlobs(ctx, now.Add(-time.Minute))
	if err != nil || len(swept) != 0 {
		t.Fatalf("re-inserted blob must be protected by refreshed created_at: swept=%v err=%v", swept, err)
	}

	// Advance clock past grace window -> now GC reaps both row and disk file.
	mu.Lock()
	now = now.Add(2 * time.Minute)
	mu.Unlock()
	swept, err = st.SweepUnreferencedBlobs(ctx, now.Add(-time.Minute))
	if err != nil || len(swept) != 1 || swept[0] != b.SHA256 {
		t.Fatalf("expected GC to reap %s, got swept=%v err=%v", b.SHA256, swept, err)
	}
	if _, _, err := st.GetBlob(ctx, b.SHA256); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after GC, got %v", err)
	}
}

func TestCommitCompactionAtomic(t *testing.T) {
	t.Parallel()
	st := openTestStore(t)
	ctx := t.Context()

	sess, err := st.CreateSession(ctx, store.Session{Title: "Compact"})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	m1, _ := st.AppendMessage(ctx, store.Message{SessionID: sess.ID, Role: store.RoleUser}, nil)
	m2, _ := st.AppendMessage(ctx, store.Message{SessionID: sess.ID, Role: store.RoleAssistant}, nil)
	m3, _ := st.AppendMessage(ctx, store.Message{SessionID: sess.ID, Role: store.RoleUser}, nil)

	c, err := st.CommitCompaction(ctx, sess.ID, []string{m1.ID}, []string{m2.ID}, store.Compaction{
		CoversThroughSeq: 2,
		SummaryText:      "Summarized turn 1.",
		FallbackUsed:     true,
		ArchivedCount:    2,
		TokensBefore:     26000,
		TokensAfter:      8500,
	})
	if err != nil || c.ID == "" {
		t.Fatalf("CommitCompaction: %+v err=%v", c, err)
	}

	msgs, _, err := st.ListMessages(ctx, sess.ID)
	if err != nil || len(msgs) != 3 {
		t.Fatalf("ListMessages: len=%d err=%v", len(msgs), err)
	}
	if msgs[0].CompactionState != store.CompactionSummarized ||
		msgs[1].CompactionState != store.CompactionDropped ||
		msgs[2].CompactionState != store.CompactionActive {
		t.Fatalf("unexpected compaction states: %v %v %v", msgs[0].CompactionState, msgs[1].CompactionState, msgs[2].CompactionState)
	}
	latest, ok, err := st.LatestCompaction(ctx, sess.ID)
	if err != nil || !ok || latest.SummaryText != "Summarized turn 1." {
		t.Fatalf("LatestCompaction: %+v ok=%v err=%v", latest, ok, err)
	}
	gotSess, _ := st.GetSession(ctx, sess.ID)
	if gotSess.LastPromptTokens != 8500 {
		t.Fatalf("expected last_prompt_tokens=8500, got %d", gotSess.LastPromptTokens)
	}
	_ = m3
}

func TestUTF8ByteCapOnToolRunInlineOutput(t *testing.T) {
	t.Parallel()
	st := openTestStore(t)
	ctx := t.Context()

	sess, _ := st.CreateSession(ctx, store.Session{Title: "UTF8"})
	msg, _ := st.AppendMessage(ctx, store.Message{SessionID: sess.ID, Role: store.RoleAssistant}, nil)

	// 30,000 3-byte runes = 90,000 UTF-8 bytes (> 65,536 bytes even though char count < 65,536).
	over := strings.Repeat("€", 30000)
	_, err := st.CreateToolRun(ctx, store.ToolRun{
		ToolCallID: "call_utf8", SessionID: sess.ID, MessageID: msg.ID,
		ToolName: "run_shell", Status: store.ToolRunSucceeded, OutputInline: &over,
	})
	if err == nil {
		t.Fatalf("expected CHECK constraint failure for > 65536 UTF-8 bytes")
	}
}

func TestApprovalExpiredRejection(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 16, 23, 0, 0, 0, time.UTC)
	st := openTestStore(t, store.WithClock(func() time.Time { return base }))
	ctx := t.Context()

	sess, _ := st.CreateSession(ctx, store.Session{Title: "Expire"})
	msg, _ := st.AppendMessage(ctx, store.Message{SessionID: sess.ID, Role: store.RoleAssistant}, nil)
	tr, _ := st.CreateToolRun(ctx, store.ToolRun{
		ToolCallID: "call_exp", SessionID: sess.ID, MessageID: msg.ID,
		ToolName: "run_shell", Status: store.ToolRunPendingApproval,
	})
	ap, err := st.CreateApproval(ctx, store.Approval{
		SessionID: sess.ID, ToolRunID: tr.ID,
		RiskSummary: "Test expiry", ExpiresAt: base.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}

	// Human clicks 1s AFTER expires_at -> must fail with ErrApprovalExpired and mark DB expired.
	_, err = st.ResolveApproval(ctx, ap.ID, store.ApprovalApprovedOnce, base.Add(time.Minute+time.Second))
	if !errors.Is(err, store.ErrApprovalExpired) {
		t.Fatalf("expected ErrApprovalExpired, got %v", err)
	}
	view, err := st.GetApprovalView(ctx, ap.ID)
	if err != nil || view.Decision != store.ApprovalExpired {
		t.Fatalf("expected expired decision in DB, got %+v err=%v", view, err)
	}
}

// Verify context cancellation propagates cleanly through store calls.
func TestCanceledContext(t *testing.T) {
	t.Parallel()
	st := openTestStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := st.ListSessions(ctx, store.SessionListFilter{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestApprovalExactExpiryBoundary(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 16, 23, 0, 0, 0, time.UTC)
	st := openTestStore(t, store.WithClock(func() time.Time { return base }))
	ctx := t.Context()

	sess, _ := st.CreateSession(ctx, store.Session{Title: "Boundary"})
	msg, _ := st.AppendMessage(ctx, store.Message{SessionID: sess.ID, Role: store.RoleAssistant}, nil)
	tr, _ := st.CreateToolRun(ctx, store.ToolRun{
		ToolCallID: "call_b", SessionID: sess.ID, MessageID: msg.ID,
		ToolName: "run_shell", Status: store.ToolRunPendingApproval,
	})
	expiresAt := base.Add(time.Minute)
	ap, err := st.CreateApproval(ctx, store.Approval{
		SessionID: sess.ID, ToolRunID: tr.ID, RiskSummary: "Boundary", ExpiresAt: expiresAt,
	})
	if err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}

	// Exact boundary resolvedAt == expiresAt must transition pending -> expired cleanly.
	resolved, err := st.ResolveApproval(ctx, ap.ID, store.ApprovalExpired, expiresAt)
	if err != nil || resolved.Decision != store.ApprovalExpired {
		t.Fatalf("expected exact-boundary ApprovalExpired to succeed, got %+v err=%v", resolved, err)
	}
}

func TestConcurrentPutBlobAndSweepNoDataLoss(t *testing.T) {
	t.Parallel()
	st := openTestStore(t)
	ctx := t.Context()

	payload := []byte("shared-content-addressed-blob-payload")
	blob, err := st.PutBlob(ctx, store.BlobPurposeToolOutput, "text/plain", "out.txt", payload)
	if err != nil {
		t.Fatalf("initial PutBlob: %v", err)
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 25 {
			_, _ = st.SweepUnreferencedBlobs(ctx, time.Now().UTC().Add(time.Hour))
		}
	})
	wg.Go(func() {
		for range 25 {
			if _, pErr := st.PutBlob(ctx, store.BlobPurposeToolOutput, "text/plain", "out.txt", payload); pErr != nil {
				t.Errorf("concurrent PutBlob failed: %v", pErr)
			}
		}
	})
	wg.Wait()

	// Final PutBlob must always be readable on disk (no torn delete after upsert).
	if _, err := st.PutBlob(ctx, store.BlobPurposeToolOutput, "text/plain", "out.txt", payload); err != nil {
		t.Fatalf("final PutBlob: %v", err)
	}
	_, got, err := st.GetBlob(ctx, blob.SHA256)
	if err != nil || string(got) != string(payload) {
		t.Fatalf("blob lost after concurrent PutBlob/Sweep: got=%q err=%v", string(got), err)
	}
}

func TestListSessionsEscapesWildcards(t *testing.T) {
	t.Parallel()
	st := openTestStore(t)
	ctx := t.Context()

	_, _ = st.CreateSession(ctx, store.Session{Title: "100% done"})
	_, _ = st.CreateSession(ctx, store.Session{Title: "1000 done"})

	page, err := st.ListSessions(ctx, store.SessionListFilter{Query: "100%"})
	if err != nil {
		t.Fatalf("ListSessions wildcard: %v", err)
	}
	if len(page.Sessions) != 1 || page.Sessions[0].Title != "100% done" {
		t.Fatalf("expected literal %% match only, got %+v", page.Sessions)
	}
}

func TestListSessionsProjectFilter(t *testing.T) {
	t.Parallel()
	st := openTestStore(t)
	ctx := t.Context()

	proj, err := st.CreateProject(ctx, store.Project{Name: "proj-x"})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	projID := proj.ID
	_, _ = st.CreateSession(ctx, store.Session{Title: "A", ProjectID: &projID})
	_, _ = st.CreateSession(ctx, store.Session{Title: "B", ProjectID: &projID})
	_, _ = st.CreateSession(ctx, store.Session{Title: "C"})

	// nil ProjectID -> all sessions.
	page, err := st.ListSessions(ctx, store.SessionListFilter{})
	if err != nil || len(page.Sessions) != 3 {
		t.Fatalf("nil ProjectID: page=%+v err=%v", page, err)
	}
	// Specific ProjectID -> only that project's sessions.
	page, err = st.ListSessions(ctx, store.SessionListFilter{ProjectID: &projID})
	if err != nil || len(page.Sessions) != 2 {
		t.Fatalf("specific ProjectID: page=%+v err=%v", page, err)
	}
	for _, s := range page.Sessions {
		if s.ProjectID == nil || *s.ProjectID != projID {
			t.Fatalf("session outside project leaked: %+v", s)
		}
	}
	// Empty-string ProjectID -> only project-less sessions.
	empty := ""
	page, err = st.ListSessions(ctx, store.SessionListFilter{ProjectID: &empty})
	if err != nil || len(page.Sessions) != 1 || page.Sessions[0].Title != "C" {
		t.Fatalf("empty ProjectID: page=%+v err=%v", page, err)
	}
}

func TestSessionPlanAndUserQuestionsV3(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	st := openTestStore(t, store.WithClock(func() time.Time { return base }))
	ctx := t.Context()

	sess, err := st.CreateSession(ctx, store.Session{Title: "PlanAndAsk"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// Empty initially.
	if _, ok, err := st.GetSessionPlan(ctx, sess.ID); err != nil || ok {
		t.Fatalf("expected no plan initially, got ok=%v err=%v", ok, err)
	}

	saved, err := st.UpsertSessionPlan(ctx, store.SessionPlan{
		SessionID: sess.ID,
		Title:     "Migration Plan",
		Items: []store.PlanItem{
			{ID: "s1", Title: "Add SQLite table", Status: store.PlanItemDone},
			{ID: "s2", Title: "Wire loop", Status: store.PlanItemInProgress, Note: "streaming"},
		},
	})
	if err != nil || len(saved.Items) != 2 {
		t.Fatalf("UpsertSessionPlan: %+v err=%v", saved, err)
	}
	gotPlan, ok, err := st.GetSessionPlan(ctx, sess.ID)
	if err != nil || !ok || gotPlan.Title != "Migration Plan" || len(gotPlan.Items) != 2 || gotPlan.Items[1].Note != "streaming" {
		t.Fatalf("GetSessionPlan: %+v ok=%v err=%v", gotPlan, ok, err)
	}

	// Question lifecycle: answer, already-answered, expired, boot recovery.
	msg, err := st.AppendMessage(ctx, store.Message{SessionID: sess.ID, Role: store.RoleAssistant}, nil)
	if err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	tr1, err := st.CreateToolRun(ctx, store.ToolRun{
		ToolCallID: "call_q1", SessionID: sess.ID, MessageID: msg.ID,
		ToolName: "ask_user", ArgsJSON: `{"question":"Proceed?"}`, GuardVerdict: store.GuardVerdictSkipped,
		Status: store.ToolRunRunning,
	})
	if err != nil {
		t.Fatalf("CreateToolRun tr1: %v", err)
	}
	q1, err := st.CreateUserQuestion(ctx, store.UserQuestion{
		SessionID:     sess.ID,
		ToolRunID:     tr1.ID,
		Question:      "Which database engine?",
		Options:       []string{"SQLite", "Postgres"},
		AllowFreeform: true,
		ExpiresAt:     base.Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateUserQuestion q1: %v", err)
	}
	pending, err := st.ListPendingUserQuestions(ctx, sess.ID)
	if err != nil || len(pending) != 1 || pending[0].ID != q1.ID {
		t.Fatalf("ListPendingUserQuestions: %+v err=%v", pending, err)
	}
	ans1, err := st.AnswerUserQuestion(ctx, q1.ID, "SQLite", "SQLite", base.Add(time.Minute))
	if err != nil || ans1.Status != store.QuestionAnswered || ans1.AnswerText == nil || *ans1.AnswerText != "SQLite" {
		t.Fatalf("AnswerUserQuestion: %+v err=%v", ans1, err)
	}
	if _, err := st.AnswerUserQuestion(ctx, q1.ID, "Postgres", "Postgres", base.Add(2*time.Minute)); !errors.Is(err, store.ErrQuestionAlreadyAnswered) {
		t.Fatalf("expected ErrQuestionAlreadyAnswered, got %v", err)
	}

	tr2, _ := st.CreateToolRun(ctx, store.ToolRun{
		ToolCallID: "call_q2", SessionID: sess.ID, MessageID: msg.ID,
		ToolName: "ask_user", ArgsJSON: `{"question":"Timeout?"}`, GuardVerdict: store.GuardVerdictSkipped,
		Status: store.ToolRunRunning,
	})
	q2, err := st.CreateUserQuestion(ctx, store.UserQuestion{
		SessionID: sess.ID, ToolRunID: tr2.ID, Question: "Late reply?",
		AllowFreeform: true, ExpiresAt: base.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateUserQuestion q2: %v", err)
	}
	if _, err := st.AnswerUserQuestion(ctx, q2.ID, "too late", "", base.Add(2*time.Minute)); !errors.Is(err, store.ErrQuestionExpired) {
		t.Fatalf("expected ErrQuestionExpired, got %v", err)
	}
	gotQ2, _ := st.GetUserQuestion(ctx, q2.ID)
	if gotQ2.Status != store.QuestionExpired {
		t.Fatalf("expected q2 status expired, got %q", gotQ2.Status)
	}

	tr3, _ := st.CreateToolRun(ctx, store.ToolRun{
		ToolCallID: "call_q3", SessionID: sess.ID, MessageID: msg.ID,
		ToolName: "ask_user", ArgsJSON: `{"question":"Recover?"}`, GuardVerdict: store.GuardVerdictSkipped,
		Status: store.ToolRunRunning,
	})
	q3, _ := st.CreateUserQuestion(ctx, store.UserQuestion{
		SessionID: sess.ID, ToolRunID: tr3.ID, Question: "Crash pending?",
		AllowFreeform: true, ExpiresAt: base.Add(5 * time.Minute),
	})
	rep, err := st.RecoverOnBoot(ctx)
	if err != nil || rep.ExpiredQuestions != 1 {
		t.Fatalf("RecoverOnBoot rep=%+v err=%v", rep, err)
	}
	gotQ3, _ := st.GetUserQuestion(ctx, q3.ID)
	if gotQ3.Status != store.QuestionExpired {
		t.Fatalf("expected q3 expired after RecoverOnBoot, got %q", gotQ3.Status)
	}

	// CASCADE delete session cleans plan.
	if _, err := st.DeleteSession(ctx, sess.ID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, ok, err := st.GetSessionPlan(ctx, sess.ID); err != nil || ok {
		t.Fatalf("expected plan deleted on cascade, ok=%v err=%v", ok, err)
	}
}

func TestMigrateV2ToV3BackupAndSchema(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "v2upgrade")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	dbPath := filepath.Join(dir, "state.db")
	rawURI := (&url.URL{Scheme: "file", Path: dbPath}).String()
	rawDB, err := sql.Open("sqlite", rawURI)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	_, err = rawDB.ExecContext(t.Context(), `
CREATE TABLE projects (id TEXT PRIMARY KEY, name TEXT NOT NULL, workspace_path TEXT NOT NULL DEFAULT '', default_preset_id TEXT NOT NULL DEFAULT 'coding-agent', default_system_prompt TEXT NOT NULL DEFAULT '', default_approval_mode TEXT NOT NULL DEFAULT 'ask', collapsed INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
CREATE TABLE sessions (id TEXT PRIMARY KEY, project_id TEXT, preset_id TEXT NOT NULL DEFAULT 'coding-agent', parent_session_id TEXT, fork_from_seq INTEGER, title TEXT NOT NULL, workspace_path TEXT NOT NULL DEFAULT '', approval_mode TEXT NOT NULL, model_id TEXT, system_prompt TEXT NOT NULL DEFAULT '', params_json TEXT NOT NULL DEFAULT '{}', cache_salt TEXT NOT NULL, qwg_session_id TEXT NOT NULL, qwg_node_id TEXT, import_source_id TEXT, enabled_mcps_json TEXT NOT NULL DEFAULT '["qwegn"]', tokens_input INTEGER NOT NULL DEFAULT 0, tokens_output INTEGER NOT NULL DEFAULT 0, tokens_cache_read INTEGER NOT NULL DEFAULT 0, last_prompt_tokens INTEGER NOT NULL DEFAULT 0, summary_files INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL, pause_reason TEXT, interrupted_on_restart INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
CREATE TABLE tool_runs (id TEXT PRIMARY KEY, tool_call_id TEXT NOT NULL, session_id TEXT NOT NULL, message_id TEXT NOT NULL, source TEXT NOT NULL, server_name TEXT NOT NULL DEFAULT 'builtin', tool_name TEXT NOT NULL, args_json TEXT NOT NULL, guard_verdict TEXT NOT NULL, guard_confidence REAL, guard_reason TEXT, guard_red_line INTEGER NOT NULL DEFAULT 0, guard_degraded INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL, exit_code INTEGER, error_code TEXT, output_inline TEXT, output_blob_id TEXT, output_bytes INTEGER NOT NULL DEFAULT 0, edited_path TEXT, edit_action TEXT, diff_unified TEXT, before_blob_id TEXT, after_blob_id TEXT, undone_at INTEGER, created_at INTEGER NOT NULL, started_at INTEGER, finished_at INTEGER);
PRAGMA user_version = 2;`)
	_ = rawDB.Close()
	if err != nil {
		t.Fatalf("seed v2 db: %v", err)
	}

	st, err := store.Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("store.Open v2->v3: %v", err)
	}
	defer func() { _ = st.Close() }()

	ver, err := st.QuickCheck(t.Context())
	if err != nil || ver != store.CurrentSchemaVersion {
		t.Fatalf("QuickCheck after v2->v3 = (%d, %v), want %d", ver, err, store.CurrentSchemaVersion)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.db.v2.bak")); err != nil {
		t.Fatalf("expected v2 backup file before upgrade: %v", err)
	}
}

func TestAgentRunsEdgesSubtreeCleanupAndBootRecoveryV4(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	st := openTestStore(t, store.WithClock(func() time.Time { return base }))
	ctx := t.Context()

	parent, err := st.CreateSession(ctx, store.Session{Title: "Parent"})
	if err != nil {
		t.Fatalf("CreateSession parent: %v", err)
	}
	child1, err := st.CreateSession(ctx, store.Session{Title: "Child1", ParentSessionID: &parent.ID})
	if err != nil {
		t.Fatalf("CreateSession child1: %v", err)
	}
	child2, err := st.CreateSession(ctx, store.Session{Title: "Child2", ParentSessionID: &parent.ID})
	if err != nil {
		t.Fatalf("CreateSession child2: %v", err)
	}

	// Default ListSessions hides internal child sessions; IncludeSubagents shows them.
	listedDefault, err := st.ListSessions(ctx, store.SessionListFilter{})
	if err != nil || len(listedDefault.Sessions) != 1 || listedDefault.Sessions[0].ID != parent.ID {
		t.Fatalf("ListSessions default = %+v err=%v", listedDefault, err)
	}
	listedAll, err := st.ListSessions(ctx, store.SessionListFilter{IncludeSubagents: true})
	if err != nil || len(listedAll.Sessions) != 3 {
		t.Fatalf("ListSessions IncludeSubagents len = %d err=%v", len(listedAll.Sessions), err)
	}

	run1, err := st.CreateAgentRun(ctx, store.AgentRun{
		ParentSessionID: parent.ID, ChildSessionID: child1.ID,
		GroupID: "grp-1", NodeKey: "scan", Role: store.AgentRoleResearch, Goal: "Inspect repo",
		Status: store.AgentRunRunning,
	})
	if err != nil {
		t.Fatalf("CreateAgentRun run1: %v", err)
	}
	run2, err := st.CreateAgentRun(ctx, store.AgentRun{
		ParentSessionID: parent.ID, ChildSessionID: child2.ID,
		GroupID: "grp-1", NodeKey: "edit", Role: store.AgentRoleCoder, Goal: "Apply fix",
		Status: store.AgentRunQueued,
	})
	if err != nil {
		t.Fatalf("CreateAgentRun run2: %v", err)
	}
	if _, err := st.CreateAgentEdge(ctx, store.AgentEdge{
		ParentSessionID: parent.ID, FromRunID: run1.ID, ToRunID: run2.ID,
	}); err != nil {
		t.Fatalf("CreateAgentEdge: %v", err)
	}

	// Child approval appears in parent's subtree pending list.
	msg, _ := st.AppendMessage(ctx, store.Message{SessionID: child2.ID, Role: store.RoleAssistant}, nil)
	tr, _ := st.CreateToolRun(ctx, store.ToolRun{
		ToolCallID: "c1", SessionID: child2.ID, MessageID: msg.ID,
		ToolName: "run_shell", ArgsJSON: `{"command":"echo hi"}`, GuardVerdict: store.GuardVerdictConfirm,
		Status: store.ToolRunPendingApproval,
	})
	ap, _ := st.CreateApproval(ctx, store.Approval{
		SessionID: child2.ID, ToolRunID: tr.ID, RiskSummary: "Subagent shell", ExpiresAt: base.Add(5 * time.Minute),
	})
	subApprovals, err := st.ListPendingApprovalsForSubtree(ctx, parent.ID)
	if err != nil || len(subApprovals) != 1 || subApprovals[0].ID != ap.ID {
		t.Fatalf("ListPendingApprovalsForSubtree = %+v err=%v", subApprovals, err)
	}

	// Boot recovery cancels queued/running agent_runs.
	rep, err := st.RecoverOnBoot(ctx)
	if err != nil || rep.CancelledAgentRuns != 2 {
		t.Fatalf("RecoverOnBoot rep=%+v err=%v", rep, err)
	}
	gotRun1, _ := st.GetAgentRun(ctx, run1.ID)
	if gotRun1.Status != store.AgentRunCancelled {
		t.Fatalf("expected run1 cancelled on boot, got %q", gotRun1.Status)
	}

	edges, err := st.ListAgentEdges(ctx, parent.ID)
	if err != nil || len(edges) != 1 || edges[0].FromRunID != run1.ID || edges[0].ToRunID != run2.ID {
		t.Fatalf("ListAgentEdges = %+v err=%v", edges, err)
	}

	// Deleting parent session removes child sessions and cascaded agent_runs.
	if _, err := st.DeleteSession(ctx, parent.ID); err != nil {
		t.Fatalf("DeleteSession parent: %v", err)
	}
	if _, err := st.GetSession(ctx, child1.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected child1 deleted with parent, got err=%v", err)
	}
}

func TestCloneActiveMessages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ws := t.TempDir()
	parent, err := st.CreateSession(ctx, store.Session{Title: "Parent", WorkspacePath: ws})
	if err != nil {
		t.Fatalf("CreateSession parent: %v", err)
	}
	child, err := st.CreateSession(ctx, store.Session{Title: "Child", WorkspacePath: ws, ParentSessionID: &parent.ID})
	if err != nil {
		t.Fatalf("CreateSession child: %v", err)
	}

	oldText := "summarized old"
	turn1Text := "active turn 1"
	reply1Text := "active reply 1"
	_, _ = st.AppendMessage(ctx, store.Message{SessionID: parent.ID, Role: store.RoleUser, CompactionState: store.CompactionSummarized}, []store.MessagePart{{Kind: store.PartText, TextBody: &oldText}})
	_, _ = st.AppendMessage(ctx, store.Message{SessionID: parent.ID, Role: store.RoleUser}, []store.MessagePart{{Kind: store.PartText, TextBody: &turn1Text}})
	_, _ = st.AppendMessage(ctx, store.Message{SessionID: parent.ID, Role: store.RoleAssistant}, []store.MessagePart{{Kind: store.PartText, TextBody: &reply1Text}})

	forkSeq, err := st.CloneActiveMessages(ctx, parent.ID, child.ID)
	if err != nil {
		t.Fatalf("CloneActiveMessages: %v", err)
	}
	if forkSeq != 3 {
		t.Fatalf("expected forkSeq=3, got %d", forkSeq)
	}

	cMsgs, cParts, err := st.ListMessages(ctx, child.ID)
	if err != nil {
		t.Fatalf("ListMessages child: %v", err)
	}
	if len(cMsgs) != 2 {
		t.Fatalf("expected 2 cloned active messages, got %d", len(cMsgs))
	}
	if got := cParts[cMsgs[0].ID][0].TextBody; got == nil || *got != "active turn 1" {
		t.Fatalf("unexpected cloned part[0]: %#v", got)
	}
	gotChild, err := st.GetSession(ctx, child.ID)
	if err != nil || gotChild.ForkFromSeq == nil || *gotChild.ForkFromSeq != 3 {
		t.Fatalf("expected child.ForkFromSeq=3, got %+v err=%v", gotChild.ForkFromSeq, err)
	}
}
