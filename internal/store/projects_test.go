package store_test

import (
	"context"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestProjectsCRUDAndSessionPropagation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	proj, err := st.CreateProject(ctx, store.Project{
		Name:                "qwegine",
		WorkspacePath:       "/tmp/qwegine-ws",
		DefaultPresetID:     "architect-planner",
		DefaultApprovalMode: config.ModeAsk,
	})
	if err != nil {
		t.Fatal(err)
	}
	if proj.ID == "" || proj.Name != "qwegine" {
		t.Fatalf("unexpected project: %+v", proj)
	}

	sess, err := st.CreateSession(ctx, store.Session{
		ProjectID:     &proj.ID,
		PresetID:      proj.DefaultPresetID,
		Title:         "Route trace",
		WorkspacePath: proj.WorkspacePath,
		ApprovalMode:  proj.DefaultApprovalMode,
	})
	if err != nil {
		t.Fatal(err)
	}

	list, err := st.ListProjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].SessionCount != 1 {
		t.Fatalf("ListProjects = %+v, want 1 project with SessionCount=1", list)
	}

	// Updating project workspace updates linked idle session workspace
	newWS := "/tmp/qwegine-ws-v2"
	collapsed := true
	updatedProj, err := st.UpdateProject(ctx, proj.ID, store.ProjectPatch{
		WorkspacePath: &newWS,
		Collapsed:     &collapsed,
	})
	if err != nil {
		t.Fatal(err)
	}
	if updatedProj.WorkspacePath != newWS || !updatedProj.Collapsed {
		t.Fatalf("updatedProj = %+v", updatedProj)
	}

	reloadedSess, err := st.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloadedSess.WorkspacePath != newWS || reloadedSess.ProjectID == nil || *reloadedSess.ProjectID != proj.ID {
		t.Fatalf("reloadedSess = %+v", reloadedSess)
	}

	// Delete project -> session survives with nil ProjectID (moved to Quick Chats)
	if err := st.DeleteProject(ctx, proj.ID); err != nil {
		t.Fatal(err)
	}
	orphaned, err := st.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if orphaned.ProjectID != nil {
		t.Fatalf("expected nil ProjectID after project delete, got %v", *orphaned.ProjectID)
	}
}
