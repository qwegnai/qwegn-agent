package store_test

import (
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/store"
)

// TestSessionArchiveUnarchiveRoundTrip verifies the archived lifecycle
// (Spec 02 §1.2): archiving stamps archived_at and clears pause_reason,
// unarchiving restores idle and clears archived_at, and unarchiving a
// non-archived session is a no-op.
func TestSessionArchiveUnarchiveRoundTrip(t *testing.T) {
	t.Parallel()
	st := openTestStore(t)
	ctx := t.Context()

	sess, err := st.CreateSession(ctx, store.Session{
		Title:       "Archive Me",
		Status:      store.SessionPaused,
		PauseReason: store.PauseReasonMaxSteps,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	archTrue, archFalse := true, false
	archived, err := st.UpdateSession(ctx, sess.ID, store.SessionPatch{Archived: &archTrue})
	if err != nil {
		t.Fatalf("archive patch: %v", err)
	}
	if archived.Status != store.SessionArchived {
		t.Fatalf("status = %q, want archived", archived.Status)
	}
	if archived.PauseReason != store.PauseReasonNone {
		t.Fatalf("pause_reason = %q, want cleared on archive", archived.PauseReason)
	}
	if archived.ArchivedAt == nil || archived.ArchivedAt.IsZero() {
		t.Fatalf("archived_at not stamped on archive: %+v", archived)
	}

	unarchived, err := st.UpdateSession(ctx, sess.ID, store.SessionPatch{Archived: &archFalse})
	if err != nil {
		t.Fatalf("unarchive patch: %v", err)
	}
	if unarchived.Status != store.SessionIdle {
		t.Fatalf("status = %q after unarchive, want idle", unarchived.Status)
	}
	if unarchived.ArchivedAt != nil {
		t.Fatalf("archived_at not cleared on unarchive: %+v", unarchived)
	}

	noop, err := st.UpdateSession(ctx, sess.ID, store.SessionPatch{Archived: &archFalse})
	if err != nil || noop.Status != store.SessionIdle {
		t.Fatalf("unarchive no-op on idle session failed: %+v err=%v", noop, err)
	}
}

// TestListSessionsOnlyArchivedFilter verifies the three-way list contract
// (Spec 02 §1.2): the default excludes archived rows, IncludeArchived returns
// everything, and OnlyArchived (which wins when both are set) returns only
// archived rows with archived_at populated.
func TestListSessionsOnlyArchivedFilter(t *testing.T) {
	t.Parallel()
	st := openTestStore(t)
	ctx := t.Context()

	for _, title := range []string{"active-1", "doomed", "active-2"} {
		if _, err := st.CreateSession(ctx, store.Session{Title: title}); err != nil {
			t.Fatalf("CreateSession %q: %v", title, err)
		}
	}
	page, err := st.ListSessions(ctx, store.SessionListFilter{Limit: 10})
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	archTrue := true
	for _, s := range page.Sessions {
		if s.Title == "doomed" {
			if _, err := st.UpdateSession(ctx, s.ID, store.SessionPatch{Archived: &archTrue}); err != nil {
				t.Fatalf("archive doomed: %v", err)
			}
		}
	}

	all, err := st.ListSessions(ctx, store.SessionListFilter{Limit: 10, IncludeArchived: true})
	if err != nil || len(all.Sessions) != 3 {
		t.Fatalf("IncludeArchived list len = %d err=%v, want 3", len(all.Sessions), err)
	}
	active, err := st.ListSessions(ctx, store.SessionListFilter{Limit: 10})
	if err != nil || len(active.Sessions) != 2 {
		t.Fatalf("default list len = %d err=%v, want 2 (archived excluded)", len(active.Sessions), err)
	}
	only, err := st.ListSessions(ctx, store.SessionListFilter{Limit: 10, OnlyArchived: true})
	if err != nil || len(only.Sessions) != 1 || only.Sessions[0].Title != "doomed" {
		t.Fatalf("OnlyArchived list = %+v err=%v, want [doomed]", only.Sessions, err)
	}
	if only.Sessions[0].ArchivedAt == nil {
		t.Fatalf("OnlyArchived row missing archived_at: %+v", only.Sessions[0])
	}
	both, err := st.ListSessions(ctx, store.SessionListFilter{Limit: 10, IncludeArchived: true, OnlyArchived: true})
	if err != nil || len(both.Sessions) != 1 {
		t.Fatalf("OnlyArchived+IncludeArchived len = %d err=%v, want 1 (OnlyArchived wins)", len(both.Sessions), err)
	}
}
