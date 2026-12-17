package store_test

import (
	"context"
	"errors"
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

	// Delete project -> cascades linked sessions and reports workspace unreferenced when no other refs exist.
	// First verify active running session blocks direct DeleteProject with ErrConflict.
	if err := st.UpdateSessionStatus(ctx, sess.ID, store.SessionRunning, store.PauseReasonNone, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteProject(ctx, proj.ID); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("expected ErrConflict deleting project with running session, got %v", err)
	}
	if err := st.UpdateSessionStatus(ctx, sess.ID, store.SessionIdle, store.PauseReasonNone, nil); err != nil {
		t.Fatal(err)
	}

	// Shared workspace project keeps WorkspaceUnreferenced=false until last reference is deleted.
	proj2, err := st.CreateProject(ctx, store.Project{
		Name:          "qwegine-copy",
		WorkspacePath: newWS,
	})
	if err != nil {
		t.Fatal(err)
	}
	ids, err := st.ListProjectSessionIDs(ctx, proj.ID)
	if err != nil || len(ids) != 1 || ids[0] != sess.ID {
		t.Fatalf("ListProjectSessionIDs = %v, %v; want [%s]", ids, err, sess.ID)
	}

	del1, err := st.DeleteProject(ctx, proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	if del1.WorkspacePath != newWS || del1.WorkspaceUnreferenced || len(del1.DeletedSessionIDs) != 1 || del1.DeletedSessionIDs[0] != sess.ID {
		t.Fatalf("unexpected del1: %+v", del1)
	}
	if _, err := st.GetSession(ctx, sess.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected cascaded session delete, got err=%v", err)
	}

	del2, err := st.DeleteProject(ctx, proj2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !del2.WorkspaceUnreferenced || del2.WorkspacePath != newWS {
		t.Fatalf("expected WorkspaceUnreferenced=true on last project delete, got %+v", del2)
	}
}
