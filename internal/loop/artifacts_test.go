package loop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/policy"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
)

type noopArtifactEngine struct{}

func (noopArtifactEngine) Info(_ context.Context) (engine.EngineInfo, error) {
	return engine.EngineInfo{ContextBudget: 32768}, nil
}

func (noopArtifactEngine) StreamChat(_ context.Context, _ engine.ChatRequest, _ func(engine.ChatChunk) error) error {
	return nil
}

func (noopArtifactEngine) Compact(_ context.Context, _ engine.CompactRequest) (engine.CompactResponse, error) {
	return engine.CompactResponse{}, nil
}

func newArtifactTestManager(t *testing.T) (*Manager, *store.Store, string, string) {
	t.Helper()
	ctx := context.Background()
	base := t.TempDir()
	dataDir := filepath.Join(base, "qwg", "agent")
	wsDir := filepath.Join(base, "ws")
	for _, d := range []string{dataDir, wsDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	st, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfgMgr, err := config.NewManager(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := policy.NewEvaluator(cfgMgr, nil)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := tools.NewRegistry(tools.RegistryDeps{Blobs: st})
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := NewManager(Deps{
		Store:        st,
		Settings:     cfgMgr,
		Engine:       noopArtifactEngine{},
		Policy:       ev,
		Broker:       policy.NewApprovalBroker(time.Minute),
		Tools:        reg,
		Hub:          NewEventHub(64),
		DataDir:      dataDir,
		AgentDataDir: filepath.Join(base, "qwg"),
		RealHomeDir:  filepath.Join(base, "home"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return mgr, st, dataDir, wsDir
}

func TestLoopArtifactsReconcileDiffPromoteDeleteAndScratch(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	mgr, st, dataDir, wsDir := newArtifactTestManager(t)

	rootSess, err := st.CreateSession(ctx, store.Session{
		Title:         "Root",
		WorkspacePath: wsDir,
		ApprovalMode:  config.ModeAsk,
	})
	if err != nil {
		t.Fatal(err)
	}
	childSess, err := st.CreateSession(ctx, store.Session{
		ParentSessionID: &rootSess.ID,
		Title:           "Child",
		WorkspacePath:   wsDir,
		ApprovalMode:    config.ModeAsk,
	})
	if err != nil {
		t.Fatal(err)
	}

	rootID, artDir, subNS := mgr.SessionArtifactPaths(ctx, childSess)
	if rootID != rootSess.ID || subNS == "" || !strings.Contains(artDir, filepath.Join("artifacts", rootSess.ID, "subagents")) {
		t.Fatalf("unexpected subagent paths: rootID=%q artDir=%q subNS=%q", rootID, artDir, subNS)
	}

	list0, err := mgr.ListArtifacts(ctx, rootSess.ID)
	if err != nil || len(list0.Artifacts) != 0 {
		t.Fatalf("expected empty list, got (%+v, %v)", list0, err)
	}

	rootArtDir := filepath.Join(dataDir, "artifacts", rootSess.ID)
	if err := os.MkdirAll(rootArtDir, 0o700); err != nil {
		t.Fatal(err)
	}
	planPath := filepath.Join(rootArtDir, "plan.md")
	if err := os.WriteFile(planPath, []byte("# Plan v1\nline1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	list1, err := mgr.ListArtifacts(ctx, rootSess.ID)
	if err != nil || len(list1.Artifacts) != 1 || list1.Artifacts[0].Version != 1 || list1.Artifacts[0].Title != "Plan v1" {
		t.Fatalf("v1 list = (%+v, %v)", list1, err)
	}
	artID := list1.Artifacts[0].ID

	if err := os.WriteFile(planPath, []byte("# Plan v2\nline1\nline2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(planPath, future, future)

	list2, err := mgr.ListArtifacts(ctx, rootSess.ID)
	if err != nil || len(list2.Artifacts) != 1 || list2.Artifacts[0].Version != 2 || !list2.Artifacts[0].HasDiff {
		t.Fatalf("v2 list = (%+v, %v)", list2, err)
	}
	diffDTO, err := mgr.DiffArtifact(ctx, rootSess.ID, artID, "")
	if err != nil || !strings.Contains(diffDTO.UnifiedDiff, "+line2") {
		t.Fatalf("DiffArtifact = (%+v, %v)", diffDTO, err)
	}

	wsDoc := filepath.Join(wsDir, "docs", "plan.md")
	if err := os.MkdirAll(filepath.Dir(wsDoc), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wsDoc, []byte("# Old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wsDiff, err := mgr.DiffArtifact(ctx, rootSess.ID, artID, "docs/plan.md")
	if err != nil || wsDiff.BaseLabel != "docs/plan.md" || !strings.Contains(wsDiff.UnifiedDiff, "-# Old") {
		t.Fatalf("DiffArtifact against_workspace = (%+v, %v)", wsDiff, err)
	}

	if _, err := mgr.PromoteArtifact(ctx, rootSess.ID, artID, ".env", true); !errors.Is(err, ErrArtifactSensitive) {
		t.Fatalf("expected ErrArtifactSensitive, got %v", err)
	}
	if _, err := mgr.PromoteArtifact(ctx, rootSess.ID, artID, "docs/plan.md", false); !errors.Is(err, ErrArtifactConflict) {
		t.Fatalf("expected ErrArtifactConflict, got %v", err)
	}
	promoted, err := mgr.PromoteArtifact(ctx, rootSess.ID, artID, "docs/plan.md", true)
	if err != nil || promoted.PromotedPath != "docs/plan.md" {
		t.Fatalf("PromoteArtifact = (%+v, %v)", promoted, err)
	}

	workDir := filepath.Join(dataDir, "scratch", rootSess.ID, "work")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "helper.py"), []byte("print('ok')\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	scFiles, _, err := mgr.ListScratchFiles(ctx, rootSess.ID)
	if err != nil || len(scFiles) != 1 || scFiles[0].Ref != "@scratch/helper.py" {
		t.Fatalf("ListScratchFiles = (%+v, %v)", scFiles, err)
	}
	if err := mgr.DeleteScratchFile(ctx, rootSess.ID, "helper.py"); err != nil {
		t.Fatalf("DeleteScratchFile: %v", err)
	}

	_ = os.Remove(planPath)
	if err := mgr.DeleteArtifact(ctx, rootSess.ID, artID); err != nil {
		t.Fatalf("DeleteArtifact: %v", err)
	}
}

func TestArtifactsPromptOrderingAndPlanModeParity(t *testing.T) {
	t.Parallel()

	instructions := "<repo_instructions>\nAGENTS marker\n</repo_instructions>"
	skills := "<skills>\nSKILLS marker\n</skills>"
	got := resolveSystemPrompt("coding-agent", "", "", instructions, skills, false, true, false, "", false)

	instIdx := strings.Index(got, "AGENTS marker")
	skillIdx := strings.Index(got, "SKILLS marker")
	artIdx := strings.Index(got, "<artifacts_and_scratch>")
	planIdx := strings.Index(got, "<plan_mode_protocol>")
	if instIdx < 0 || skillIdx < 0 || artIdx < 0 || planIdx < 0 {
		t.Fatalf("missing expected prompt sections in: %s", got)
	}
	if instIdx >= skillIdx || skillIdx >= artIdx || artIdx >= planIdx {
		t.Fatalf("unexpected section order: inst=%d skill=%d art=%d plan=%d", instIdx, skillIdx, artIdx, planIdx)
	}

	planPrompt := planModeSystemPromptSection()
	if !strings.Contains(planPrompt, "@artifacts/<file>") || !strings.Contains(planPrompt, "IS permitted") {
		t.Fatalf("planModeSystemPromptSection must allow @artifacts writes: %s", planPrompt)
	}

	roPrompt := artifactsAndScratchReadOnlyPromptSection()
	if !strings.Contains(roPrompt, "@artifacts/<filename>") || !strings.Contains(roPrompt, "@scratch/<filename>") || !strings.Contains(roPrompt, "read_file") {
		t.Fatalf("artifactsAndScratchReadOnlyPromptSection missing read guidance: %s", roPrompt)
	}
}
