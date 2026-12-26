package server_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/store"
)

// TestListSessionsProjectIdFilter verifies GET /v1/agent/sessions exposes the
// presence-sensitive project_id filter (Spec 02 §1.4): absent = no project
// filter, empty value = project-less sessions only, otherwise exact match,
// with keyset pagination scoped to the project.
func TestListSessionsProjectIdFilter(t *testing.T) {
	t.Parallel()
	env := newServerTestEnv(t, 4)
	ctx := t.Context()

	proj, err := env.st.CreateProject(ctx, store.Project{Name: "proj-a", WorkspacePath: env.wsDir})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	projID := proj.ID
	pid := projID
	for _, title := range []string{"In Project 1", "In Project 2", "In Project 3"} {
		if _, err := env.st.CreateSession(ctx, store.Session{Title: title, ProjectID: &pid}); err != nil {
			t.Fatalf("create session %q: %v", title, err)
		}
	}
	if _, err := env.st.CreateSession(ctx, store.Session{Title: "No Project"}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	list := func(query string) (sessions []map[string]any, nextCursor string) {
		t.Helper()
		resp := env.doReq(t, http.MethodGet, "/v1/agent/sessions"+query, "", nil)
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("list status = %d for %s", resp.StatusCode, query)
		}
		var out struct {
			Sessions   []map[string]any `json:"sessions"`
			NextCursor *string          `json:"next_cursor"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode list response: %v", err)
		}
		if out.NextCursor != nil {
			nextCursor = *out.NextCursor
		}
		return out.Sessions, nextCursor
	}

	if got, _ := list(""); len(got) != 4 {
		t.Fatalf("expected 4 sessions without project_id filter, got %d", len(got))
	}
	got, _ := list("?project_id=" + projID)
	if len(got) != 3 {
		t.Fatalf("expected 3 sessions for project_id=%s, got %d", projID, len(got))
	}
	for _, s := range got {
		if s["project_id"] != projID {
			t.Fatalf("session outside project leaked: %+v", s)
		}
	}
	got, _ = list("?project_id=")
	if len(got) != 1 || got[0]["title"] != "No Project" {
		t.Fatalf("expected only the project-less session for empty project_id, got %+v", got)
	}
	if got, _ = list("?project_id=does-not-exist"); len(got) != 0 {
		t.Fatalf("expected 0 sessions for unknown project, got %d", len(got))
	}

	page1, cursor1 := list("?project_id=" + projID + "&limit=2")
	if len(page1) != 2 || cursor1 == "" {
		t.Fatalf("expected 2 sessions + next_cursor, got %d sessions, cursor=%q", len(page1), cursor1)
	}
	page2, _ := list("?project_id=" + projID + "&limit=2&cursor=" + url.QueryEscape(cursor1))
	if len(page2) != 1 {
		t.Fatalf("expected 1 remaining session on page 2, got %d", len(page2))
	}
	seen := map[string]bool{}
	for _, s := range append(page1, page2...) {
		name, _ := s["title"].(string)
		if seen[name] {
			t.Fatalf("duplicate session across pages: %q", name)
		}
		seen[name] = true
	}
}
