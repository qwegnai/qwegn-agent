package server_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

// TestListSessionsOnlyArchivedParam verifies GET /v1/agent/sessions
// only_archived (Spec 02 §1.2): archived-only listing, archived_at exposure
// in the SessionSummary DTO, the PATCH archive/unarchive round-trip, and the
// dedicated 409 SESSION_ARCHIVED mapping for turns on archived sessions.
func TestListSessionsOnlyArchivedParam(t *testing.T) {
	t.Parallel()
	env := newServerTestEnv(t, 4)
	ctx := t.Context()

	active, err := env.st.CreateSession(ctx, store.Session{Title: "Active One"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	doomed, err := env.st.CreateSession(ctx, store.Session{Title: "Doomed One"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	archTrue := true
	if _, err := env.st.UpdateSession(ctx, doomed.ID, store.SessionPatch{Archived: &archTrue}); err != nil {
		t.Fatalf("archive: %v", err)
	}

	list := func(query string) []map[string]any {
		t.Helper()
		resp := env.doReq(t, http.MethodGet, "/v1/agent/sessions"+query, "", nil)
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("list status = %d for %s", resp.StatusCode, query)
		}
		var out struct {
			Sessions []map[string]any `json:"sessions"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode list response: %v", err)
		}
		return out.Sessions
	}

	if got := list(""); len(got) != 1 || got[0]["id"] != active.ID {
		t.Fatalf("default list = %+v, want only the active session", got)
	}
	only := list("?only_archived=true")
	if len(only) != 1 || only[0]["id"] != doomed.ID {
		t.Fatalf("only_archived list = %+v, want only %s", only, doomed.ID)
	}
	if only[0]["status"] != "archived" || only[0]["archived_at"] == nil {
		t.Fatalf("archived DTO missing status/archived_at: %+v", only[0])
	}
	if got := list("?include_archived=true"); len(got) != 2 {
		t.Fatalf("include_archived list len = %d, want 2", len(got))
	}

	// PATCH unarchive restores idle and clears archived_at.
	resp := env.doReq(t, http.MethodPatch, "/v1/agent/sessions/"+doomed.ID, `{"archived":false}`, nil)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH unarchive status = %d", resp.StatusCode)
	}
	var out struct {
		Session map[string]any `json:"session"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode patch response: %v", err)
	}
	if out.Session["status"] != "idle" || out.Session["archived_at"] != nil {
		t.Fatalf("unarchived session = %+v, want idle with null archived_at", out.Session)
	}

	// A turn on an archived session maps to 409 SESSION_ARCHIVED (not SESSION_BUSY).
	env.lp.startTurnErr = loop.ErrSessionArchived
	resp2 := env.doReq(t, http.MethodPost, "/v1/agent/sessions/"+doomed.ID+"/turns", `{"content":"hello"}`, nil)
	defer func() { _ = resp2.Body.Close() }()
	if resp2.StatusCode != http.StatusConflict {
		t.Fatalf("turn on archived status = %d, want 409", resp2.StatusCode)
	}
	var errBody struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp2.Body).Decode(&errBody); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if errBody.Error.Code != "SESSION_ARCHIVED" {
		t.Fatalf("error code = %q, want SESSION_ARCHIVED", errBody.Error.Code)
	}
}
