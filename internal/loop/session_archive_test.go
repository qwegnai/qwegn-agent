package loop_test

import (
	"errors"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

// TestArchivedSessionRejectsMutations verifies that archived sessions are
// protected from turns, continue, and compaction with the dedicated
// loop.ErrSessionArchived (Spec 02 §1.2), so the UI can distinguish
// "archived" from "busy" instead of overloading ErrSessionBusy.
func TestArchivedSessionRejectsMutations(t *testing.T) {
	t.Parallel()
	h := newTestHarness(t, &fakeEngine{}, config.ModeReadOnly)
	ctx := t.Context()

	archTrue := true
	archived, err := h.st.UpdateSession(ctx, h.sess.ID, store.SessionPatch{Archived: &archTrue})
	if err != nil {
		t.Fatalf("archive: %v", err)
	}
	if archived.Status != store.SessionArchived {
		t.Fatalf("status = %q, want archived", archived.Status)
	}

	if _, err := h.mgr.StartTurn(ctx, archived.ID, loop.TurnRequest{Content: "hello"}); !errors.Is(err, loop.ErrSessionArchived) {
		t.Fatalf("StartTurn on archived = %v, want ErrSessionArchived", err)
	}
	if _, err := h.mgr.ContinuePaused(ctx, archived.ID, 0); !errors.Is(err, loop.ErrSessionArchived) {
		t.Fatalf("ContinuePaused on archived = %v, want ErrSessionArchived", err)
	}
	if _, _, err := h.mgr.CompactNow(ctx, archived.ID, 0); !errors.Is(err, loop.ErrSessionArchived) {
		t.Fatalf("CompactNow on archived = %v, want ErrSessionArchived", err)
	}
}
