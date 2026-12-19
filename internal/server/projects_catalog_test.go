package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/server"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestProjectsPresetsSkillsMCPAndMentionsRoutes(t *testing.T) {
	t.Parallel()
	env := newServerTestEnv(t, 8)

	// Git repo inside allowed workspace root
	ws := env.wsDir
	if err := os.MkdirAll(filepath.Join(ws, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".git", "HEAD"), []byte("ref: refs/heads/feat/compact-ui\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(ws, ".qwg", "skills", "custom-ws-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: custom-ws-skill\ndescription: Project skill\n---\nBody.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Create Project -> git_branch populated
	projBody, _ := json.Marshal(map[string]any{
		"name":                  "qwegine",
		"workspace_root":        ws,
		"default_preset_id":     "architect-planner",
		"default_approval_mode": "ask",
	})
	pResp := env.doReq(t, http.MethodPost, "/v1/agent/projects", string(projBody), nil)
	var projOut struct {
		Project map[string]any `json:"project"`
	}
	_ = json.NewDecoder(pResp.Body).Decode(&projOut)
	_ = pResp.Body.Close()
	if pResp.StatusCode != http.StatusCreated {
		t.Fatalf("create project status = %d", pResp.StatusCode)
	}
	projID, _ := projOut.Project["id"].(string)
	if projID == "" || projOut.Project["git_branch"] != "feat/compact-ui" {
		t.Fatalf("unexpected project payload: %+v", projOut.Project)
	}

	// 2. Create Session inside Project -> inherits workspace_root, preset_id, approval_mode
	sBody, _ := json.Marshal(map[string]any{"project_id": projID, "title": "Inherited Chat"})
	sResp := env.doReq(t, http.MethodPost, "/v1/agent/sessions", string(sBody), nil)
	var sessOut struct {
		Session map[string]any `json:"session"`
	}
	_ = json.NewDecoder(sResp.Body).Decode(&sessOut)
	_ = sResp.Body.Close()
	if sResp.StatusCode != http.StatusCreated {
		t.Fatalf("create session status = %d", sResp.StatusCode)
	}
	sessID, _ := sessOut.Session["id"].(string)
	if sessOut.Session["workspace_root"] != ws || sessOut.Session["preset_id"] != "architect-planner" || sessOut.Session["approval_mode"] != "ask" || sessOut.Session["git_branch"] != "feat/compact-ui" {
		t.Fatalf("session did not inherit project fields: %+v", sessOut.Session)
	}
	if _, ok := sessOut.Session["git_worktree"]; !ok {
		t.Fatalf("session DTO missing git_worktree field: %+v", sessOut.Session)
	}

	// 3. Presets + Skills + MCP Servers
	prResp := env.doReq(t, http.MethodGet, "/v1/agent/presets", "", nil)
	var prOut struct {
		Presets []config.SystemPreset `json:"presets"`
	}
	_ = json.NewDecoder(prResp.Body).Decode(&prOut)
	_ = prResp.Body.Close()
	if prResp.StatusCode != http.StatusOK || len(prOut.Presets) < 7 {
		t.Fatalf("unexpected presets response: %d len=%d", prResp.StatusCode, len(prOut.Presets))
	}

	skResp := env.doReq(t, http.MethodGet, "/v1/agent/skills?workspace="+ws, "", nil)
	var skOut struct {
		Skills []config.SkillEntry `json:"skills"`
	}
	_ = json.NewDecoder(skResp.Body).Decode(&skOut)
	_ = skResp.Body.Close()
	if skResp.StatusCode != http.StatusOK || len(skOut.Skills) == 0 || skOut.Skills[0].Name != "custom-ws-skill" {
		t.Fatalf("unexpected skills response: %d %+v", skResp.StatusCode, skOut.Skills)
	}

	// Add a new skill on disk and verify POST /v1/agent/skills/reload returns the live diff.
	newSkillDir := filepath.Join(ws, ".qwg", "skills", "reloaded-ws-skill")
	if err := os.MkdirAll(newSkillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newSkillDir, "SKILL.md"), []byte("---\nname: reloaded-ws-skill\ndescription: Added live.\n---\nBody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	relBody, _ := json.Marshal(map[string]string{"workspace": ws})
	relResp := env.doReq(t, http.MethodPost, "/v1/agent/skills/reload", string(relBody), nil)
	var relOut config.SkillReloadSummary
	_ = json.NewDecoder(relResp.Body).Decode(&relOut)
	_ = relResp.Body.Close()
	if relResp.StatusCode != http.StatusOK || len(relOut.Added) != 1 || relOut.Added[0] != "reloaded-ws-skill" || relOut.Total < 2 || relOut.Revision < 2 {
		t.Fatalf("unexpected skills reload response: %d %+v", relResp.StatusCode, relOut)
	}

	refResp := env.doReq(t, http.MethodGet, "/v1/agent/skills?workspace="+ws+"&refresh=1", "", nil)
	var refOut struct {
		Skills   []config.SkillEntry `json:"skills"`
		Revision uint64              `json:"revision"`
	}
	_ = json.NewDecoder(refResp.Body).Decode(&refOut)
	_ = refResp.Body.Close()
	if refResp.StatusCode != http.StatusOK || len(refOut.Skills) != relOut.Total || refOut.Revision != relOut.Revision {
		t.Fatalf("unexpected skills refresh=1 response: %d %+v", refResp.StatusCode, refOut)
	}

	mcpResp := env.doReq(t, http.MethodGet, "/v1/agent/mcp/servers", "", nil)
	var mcpOut struct {
		Servers    []config.MCPServerStatus `json:"servers"`
		ReadyCount int                      `json:"ready_count"`
		Presets    []config.MCPServerPreset `json:"presets"`
	}
	_ = json.NewDecoder(mcpResp.Body).Decode(&mcpOut)
	_ = mcpResp.Body.Close()
	if mcpResp.StatusCode != http.StatusOK || len(mcpOut.Servers) != 1 || mcpOut.ReadyCount != 1 || len(mcpOut.Presets) < 2 {
		t.Fatalf("unexpected mcp servers response: %d %+v", mcpResp.StatusCode, mcpOut)
	}

	// 4. @file mention files route
	fResp := env.doReq(t, http.MethodGet, "/v1/agent/sessions/"+sessID+"/files?q=main", "", nil)
	var fOut struct {
		Files []string `json:"files"`
	}
	_ = json.NewDecoder(fResp.Body).Decode(&fOut)
	_ = fResp.Body.Close()
	if fResp.StatusCode != http.StatusOK || len(fOut.Files) == 0 || fOut.Files[0] != "main.go" {
		t.Fatalf("unexpected files mention response: %d %+v", fResp.StatusCode, fOut.Files)
	}
}

func TestDeleteProjectAndSessionCleanupPreservesWorkingDirectory(t *testing.T) {
	t.Parallel()
	env := newServerTestEnv(t, 4)

	ws := env.wsDir
	mainFile := filepath.Join(ws, "main.go")
	subFile := filepath.Join(ws, "sub", "keep.txt")
	if err := os.MkdirAll(filepath.Dir(subFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mainFile, []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subFile, []byte("do not delete\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	createProj := func(name string) string {
		body, _ := json.Marshal(map[string]any{"name": name, "workspace_root": ws})
		resp := env.doReq(t, http.MethodPost, "/v1/agent/projects", string(body), nil)
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create project %s status = %d", name, resp.StatusCode)
		}
		var out struct {
			Project map[string]any `json:"project"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		id, _ := out.Project["id"].(string)
		return id
	}
	createSess := func(projID, title string) string {
		body, _ := json.Marshal(map[string]any{"project_id": projID, "title": title})
		resp := env.doReq(t, http.MethodPost, "/v1/agent/sessions", string(body), nil)
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create session %s status = %d", title, resp.StatusCode)
		}
		var out struct {
			Session map[string]any `json:"session"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		id, _ := out.Session["id"].(string)
		return id
	}

	projA := createProj("proj-a")
	projB := createProj("proj-b")
	sessA1 := createSess(projA, "A1")
	sessA2 := createSess(projA, "A2")
	sessB1 := createSess(projB, "B1")

	for _, dir := range []string{
		filepath.Join(env.dataDir, "scratch", sessA1, "env", "tmp"),
		filepath.Join(env.dataDir, "scratch", sessA2, "env", "tmp"),
		filepath.Join(env.dataDir, "scratch", sessB1, "env", "tmp"),
		filepath.Join(env.dataDir, "scratch", "projects", projA),
		filepath.Join(env.dataDir, "scratch", "projects", projB),
		filepath.Join(env.dataDir, "workspaces", projA),
		filepath.Join(env.dataDir, "workspaces", projB),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "marker"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Missing ?confirm=true must be rejected with 400 CONFIRMATION_REQUIRED and delete nothing.
	unconfResp := env.doReq(t, http.MethodDelete, "/v1/agent/projects/"+projA, "", nil)
	_ = unconfResp.Body.Close()
	if unconfResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 without ?confirm=true, got %d", unconfResp.StatusCode)
	}
	if _, err := env.st.GetProject(t.Context(), projA); err != nil {
		t.Fatalf("project A should remain after unconfirmed delete: %v", err)
	}

	// Delete Project A with ?confirm=true -> deletes projA, sessA1, sessA2, and their scratch/workspaces,
	// while keeping projB's scratch and leaving wsDir files untouched.
	delAResp := env.doReq(t, http.MethodDelete, "/v1/agent/projects/"+projA+"?confirm=true", "", nil)
	var delAOut struct {
		Deleted                 bool     `json:"deleted"`
		ProjectID               string   `json:"project_id"`
		DeletedSessionIDs       []string `json:"deleted_session_ids"`
		WorkspaceUnreferenced   bool     `json:"workspace_unreferenced"`
		WorkingDirectoryTouched bool     `json:"working_directory_touched"`
	}
	_ = json.NewDecoder(delAResp.Body).Decode(&delAOut)
	_ = delAResp.Body.Close()
	if delAResp.StatusCode != http.StatusOK || !delAOut.Deleted || delAOut.WorkspaceUnreferenced || delAOut.WorkingDirectoryTouched || len(delAOut.DeletedSessionIDs) != 2 {
		t.Fatalf("unexpected project A delete response: status=%d body=%+v", delAResp.StatusCode, delAOut)
	}

	for _, gone := range []string{
		filepath.Join(env.dataDir, "scratch", sessA1),
		filepath.Join(env.dataDir, "scratch", sessA2),
		filepath.Join(env.dataDir, "scratch", "projects", projA),
		filepath.Join(env.dataDir, "workspaces", projA),
	} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("expected %s removed, stat err=%v", gone, err)
		}
	}
	for _, kept := range []string{
		filepath.Join(env.dataDir, "scratch", sessB1),
		filepath.Join(env.dataDir, "scratch", "projects", projB),
		filepath.Join(env.dataDir, "workspaces", projB),
	} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("expected projB path %s preserved: %v", kept, err)
		}
	}

	// Delete last session of Project B -> cleans session scratch + project scratch, keeps working directory untouched.
	delB1Resp := env.doReq(t, http.MethodDelete, "/v1/agent/sessions/"+sessB1+"?confirm=true", "", nil)
	_ = delB1Resp.Body.Close()
	if delB1Resp.StatusCode != http.StatusOK {
		t.Fatalf("delete sessB1 status = %d", delB1Resp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(env.dataDir, "scratch", "projects", projB)); !os.IsNotExist(err) {
		t.Errorf("expected projB scratch removed after last session delete, stat err=%v", err)
	}

	// Delete Project B -> workspace becomes unreferenced and lock is released.
	delBResp := env.doReq(t, http.MethodDelete, "/v1/agent/projects/"+projB+"?confirm=true", "", nil)
	var delBOut struct {
		WorkspaceUnreferenced bool `json:"workspace_unreferenced"`
	}
	_ = json.NewDecoder(delBResp.Body).Decode(&delBOut)
	_ = delBResp.Body.Close()
	if delBResp.StatusCode != http.StatusOK || !delBOut.WorkspaceUnreferenced {
		t.Fatalf("expected projB delete 200 with workspace_unreferenced=true, got %d %+v", delBResp.StatusCode, delBOut)
	}
	if _, err := os.Stat(filepath.Join(env.dataDir, "workspaces", projB)); !os.IsNotExist(err) {
		t.Errorf("expected projB managed workspace removed, stat err=%v", err)
	}

	env.lp.mu.Lock()
	released := append([]string(nil), env.lp.releasedWorkspaces...)
	env.lp.mu.Unlock()
	if len(released) != 1 || released[0] != ws {
		t.Fatalf("expected ReleaseWorkspaceLock once for %q, got %v", ws, released)
	}

	// Working directory and all files inside it must be completely untouched.
	if got, err := os.ReadFile(mainFile); err != nil || string(got) != "package main\n" {
		t.Fatalf("working directory main.go altered/missing: %q err=%v", string(got), err)
	}
	if got, err := os.ReadFile(subFile); err != nil || string(got) != "do not delete\n" {
		t.Fatalf("working directory sub/keep.txt altered/missing: %q err=%v", string(got), err)
	}
}

func TestWorkspaceCreatePickAndCreateIfMissingProject(t *testing.T) {
	t.Parallel()

	pickedDir := ""
	var cancelNext bool
	env := newServerTestEnv(t, 4, server.WithWorkspacePicker(func(_ context.Context, _, _ string) (string, bool, error) {
		if cancelNext {
			return "", true, nil
		}
		return pickedDir, false, nil
	}))

	newDir := filepath.Join(env.wsDir, "new-sub", "tmp")
	createBody, _ := json.Marshal(map[string]any{"path": newDir})
	cResp := env.doReq(t, http.MethodPost, "/v1/agent/workspaces/create", string(createBody), nil)
	var cOut struct {
		CanonicalPath string `json:"canonical_path"`
		Exists        bool   `json:"exists"`
		IsDir         bool   `json:"is_dir"`
		AgentAllowed  bool   `json:"agent_allowed"`
		Created       bool   `json:"created"`
	}
	_ = json.NewDecoder(cResp.Body).Decode(&cOut)
	_ = cResp.Body.Close()
	if cResp.StatusCode != http.StatusOK || !cOut.Created || !cOut.Exists || !cOut.IsDir || !cOut.AgentAllowed || cOut.CanonicalPath != newDir {
		t.Fatalf("create workspace = %d %+v", cResp.StatusCode, cOut)
	}

	pickedDir = newDir
	pResp := env.doReq(t, http.MethodPost, "/v1/agent/workspaces/pick", `{"prompt":"Choose folder"}`, nil)
	var pOut struct {
		Cancelled     bool   `json:"cancelled"`
		CanonicalPath string `json:"canonical_path"`
		AgentAllowed  bool   `json:"agent_allowed"`
	}
	_ = json.NewDecoder(pResp.Body).Decode(&pOut)
	_ = pResp.Body.Close()
	if pResp.StatusCode != http.StatusOK || pOut.Cancelled || !pOut.AgentAllowed || pOut.CanonicalPath != newDir {
		t.Fatalf("pick workspace = %d %+v", pResp.StatusCode, pOut)
	}

	cancelNext = true
	cancelResp := env.doReq(t, http.MethodPost, "/v1/agent/workspaces/pick", `{}`, nil)
	var cancelOut struct {
		Cancelled bool `json:"cancelled"`
	}
	_ = json.NewDecoder(cancelResp.Body).Decode(&cancelOut)
	_ = cancelResp.Body.Close()
	if cancelResp.StatusCode != http.StatusOK || !cancelOut.Cancelled {
		t.Fatalf("cancel pick = %d %+v", cancelResp.StatusCode, cancelOut)
	}

	missingNoCreate := filepath.Join(env.wsDir, "tmp-no-create")
	projFailBody, _ := json.Marshal(map[string]any{"name": "Fail", "workspace_root": missingNoCreate})
	fResp := env.doReq(t, http.MethodPost, "/v1/agent/projects", string(projFailBody), nil)
	_ = fResp.Body.Close()
	if fResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("create project missing dir without flag = %d, want 400", fResp.StatusCode)
	}

	autoDir := filepath.Join(env.wsDir, "tmp-auto-create")
	projOKBody, _ := json.Marshal(map[string]any{"name": "AutoTmp", "workspace_root": autoDir, "create_if_missing": true})
	okResp := env.doReq(t, http.MethodPost, "/v1/agent/projects", string(projOKBody), nil)
	var okOut struct {
		Project map[string]any `json:"project"`
	}
	_ = json.NewDecoder(okResp.Body).Decode(&okOut)
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusCreated || okOut.Project["workspace_root"] != autoDir {
		t.Fatalf("create project with create_if_missing = %d %+v", okResp.StatusCode, okOut)
	}

	home, _ := os.UserHomeDir()
	badBody, _ := json.Marshal(map[string]any{"path": filepath.Join(home, ".qwg", "nope-dir")})
	badResp := env.doReq(t, http.MethodPost, "/v1/agent/workspaces/create", string(badBody), nil)
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("create protected .qwg subdir = %d, want 403", badResp.StatusCode)
	}
}

func TestUndoLastTurnRoute(t *testing.T) {
	t.Parallel()
	env := newServerTestEnv(t, 4)

	sResp := env.doReq(t, http.MethodPost, "/v1/agent/sessions", `{"title":"Undo Route"}`, nil)
	var sOut struct {
		Session struct {
			ID string `json:"id"`
		} `json:"session"`
	}
	_ = json.NewDecoder(sResp.Body).Decode(&sOut)
	_ = sResp.Body.Close()
	sid := sOut.Session.ID

	tResp := env.doReq(t, http.MethodPost, "/v1/agent/sessions/"+sid+"/turns", `{"content":"undo me"}`, nil)
	_ = tResp.Body.Close()
	if tResp.StatusCode != http.StatusAccepted {
		t.Fatalf("start turn = %d, want 202", tResp.StatusCode)
	}

	uResp := env.doReq(t, http.MethodPost, "/v1/agent/sessions/"+sid+"/undo-last-turn", `{}`, nil)
	var uOut struct {
		Undone          bool   `json:"undone"`
		RemovedMessages int    `json:"removed_messages"`
		RestoredPrompt  string `json:"restored_prompt"`
	}
	_ = json.NewDecoder(uResp.Body).Decode(&uOut)
	_ = uResp.Body.Close()
	if uResp.StatusCode != http.StatusOK || !uOut.Undone || uOut.RemovedMessages < 1 || uOut.RestoredPrompt != "undo me" {
		t.Fatalf("undo-last-turn = %d %+v", uResp.StatusCode, uOut)
	}
}

type fakeReloadMCPCatalog struct {
	mu      sync.Mutex
	servers []config.MCPServerStatus
}

func (f *fakeReloadMCPCatalog) Health(_ context.Context) (bool, []string) {
	return true, []string{"qwg_vault_query"}
}

func (f *fakeReloadMCPCatalog) ServerStatuses(_ context.Context) []config.MCPServerStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]config.MCPServerStatus, len(f.servers))
	copy(out, f.servers)
	return out
}

func (f *fakeReloadMCPCatalog) Reconnect(_ context.Context, name string) (config.MCPServerStatus, error) {
	return config.MCPServerStatus{ID: name, Name: name, Status: config.MCPStatusConnected}, nil
}

func (f *fakeReloadMCPCatalog) Reload(_ context.Context, externals []config.ExternalMCPServerConfig) []config.MCPServerStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	next := []config.MCPServerStatus{{
		ID:        "qwegn",
		Name:      "qwegn",
		Origin:    "built-in /mcp",
		Transport: "http",
		Status:    config.MCPStatusConnected,
	}}
	for _, ext := range externals {
		if !ext.IsEnabled() {
			continue
		}
		next = append(next, config.MCPServerStatus{
			ID:        ext.Name,
			Name:      ext.Name,
			Origin:    "external " + ext.Transport,
			Transport: ext.Transport,
			Status:    config.MCPStatusConnected,
		})
	}
	f.servers = next
	out := make([]config.MCPServerStatus, len(next))
	copy(out, next)
	return out
}

func TestReloadMCPServersRereadsDiskConfigAndRejectsInvalidJSON(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	dataDir := filepath.Join(base, "agent")
	wsDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgMgr, err := config.NewManager(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub := loop.NewEventHub(4)
	cat := &fakeReloadMCPCatalog{
		servers: []config.MCPServerStatus{{ID: "qwegn", Name: "qwegn", Status: config.MCPStatusConnected}},
	}
	srv, err := server.New(server.Deps{
		Listen: server.ListenConfig{
			Mode:        server.ListenLoopbackTCP,
			Address:     "127.0.0.1:0",
			AuthToken:   testToken,
			MaxSSEConns: 4,
		},
		Loop:       &fakeLoop{st: st, hub: hub},
		Store:      st,
		Settings:   cfgMgr,
		Engine:     &fakeEngineHealth{vaultRoots: []string{wsDir}},
		MCPProbe:   cat,
		MCPCatalog: cat,
		DataDir:    dataDir,
		Version:    "0.1.0-test",
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		ts.Close()
	})

	doPostReload := func() *http.Response {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, ts.URL+"/v1/agent/mcp/reload", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+testToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("POST reload: %v", err)
		}
		return resp
	}

	// Write agent-mcp.json on disk and verify POST /v1/agent/mcp/reload picks it up.
	mcpPath := filepath.Join(base, "agent-mcp.json")
	if err := os.WriteFile(mcpPath, []byte(`{"servers":[{"name":"docs","transport":"http","url":"http://127.0.0.1:9999/mcp"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	resp := doPostReload()
	var out struct {
		Servers    []config.MCPServerStatus `json:"servers"`
		ReadyCount int                      `json:"ready_count"`
		TotalCount int                      `json:"total_count"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || out.TotalCount != 2 || out.ReadyCount != 2 || out.Servers[1].Name != "docs" {
		t.Fatalf("reload response = %d %+v", resp.StatusCode, out)
	}

	// Invalid JSON returns 400 INVALID_MCP_CONFIG and leaves active servers intact.
	if err := os.WriteFile(mcpPath, []byte(`{"servers":[{`), 0o600); err != nil {
		t.Fatal(err)
	}
	badResp := doPostReload()
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid config reload status = %d, want 400", badResp.StatusCode)
	}
	if cur := cat.ServerStatuses(context.Background()); len(cur) != 2 || cur[1].Name != "docs" {
		t.Fatalf("expected active servers preserved on invalid config, got %+v", cur)
	}
}

func TestMCPCuratedPresetEnableToggleAndRemove(t *testing.T) {
	t.Parallel()
	cat := &fakeReloadMCPCatalog{
		servers: []config.MCPServerStatus{{ID: "qwegn", Name: "qwegn", Origin: "built-in /mcp", Transport: "http", Status: config.MCPStatusConnected}},
	}
	base := t.TempDir()
	dataDir := filepath.Join(base, "agent")
	wsDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgMgr, err := config.NewManager(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub := loop.NewEventHub(4)
	srv, err := server.New(server.Deps{
		Listen: server.ListenConfig{
			Mode:        server.ListenLoopbackTCP,
			Address:     "127.0.0.1:0",
			AuthToken:   testToken,
			MaxSSEConns: 4,
		},
		Loop:       &fakeLoop{st: st, hub: hub},
		Store:      st,
		Settings:   cfgMgr,
		Engine:     &fakeEngineHealth{vaultRoots: []string{wsDir}},
		MCPProbe:   cat,
		MCPCatalog: cat,
		DataDir:    dataDir,
		Version:    "0.1.0-test",
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		ts.Close()
	})

	type mcpRespDTO struct {
		Servers    []config.MCPServerStatus `json:"servers"`
		ReadyCount int                      `json:"ready_count"`
		TotalCount int                      `json:"total_count"`
		Presets    []config.MCPServerPreset `json:"presets"`
		ConfigPath string                   `json:"config_path"`
	}
	doMCPReq := func(method, path, body string) (int, mcpRespDTO) {
		t.Helper()
		var bodyReader *strings.Reader
		if body != "" {
			bodyReader = strings.NewReader(body)
		} else {
			bodyReader = strings.NewReader("")
		}
		req, _ := http.NewRequestWithContext(context.Background(), method, ts.URL+path, bodyReader)
		req.Header.Set("Authorization", "Bearer "+testToken)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer func() { _ = resp.Body.Close() }()
		var out mcpRespDTO
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// Unknown preset -> 404
	if code, _ := doMCPReq(http.MethodPost, "/v1/agent/mcp/presets/unknown/enable", "{}"); code != http.StatusNotFound {
		t.Fatalf("unknown preset status = %d, want 404", code)
	}

	// Enable playwright preset -> 200, writes agent-mcp.json (0o600), connects server
	code, out := doMCPReq(http.MethodPost, "/v1/agent/mcp/presets/playwright/enable", "{}")
	if code != http.StatusOK || len(out.Servers) != 2 || out.TotalCount != 2 || out.ReadyCount != 2 {
		t.Fatalf("enable playwright = (%d, %+v)", code, out)
	}
	if out.Servers[0].Removable || !out.Servers[1].Removable || !out.Servers[1].Enabled || out.Servers[1].Name != "playwright" {
		t.Fatalf("unexpected removable/enabled flags: %+v", out.Servers)
	}
	info, err := os.Stat(filepath.Join(base, "agent-mcp.json"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("agent-mcp.json stat err=%v perm=%v", err, info.Mode().Perm())
	}

	// Disable playwright -> remains visible with status="disabled", total_count drops to 1
	code, out = doMCPReq(http.MethodPatch, "/v1/agent/mcp/servers/playwright", `{"enabled":false}`)
	if code != http.StatusOK || len(out.Servers) != 2 || out.TotalCount != 1 || out.ReadyCount != 1 {
		t.Fatalf("disable playwright = (%d, %+v)", code, out)
	}
	if out.Servers[1].Status != config.MCPStatusDisabled || out.Servers[1].Enabled {
		t.Fatalf("expected disabled status, got %+v", out.Servers[1])
	}

	// Re-enable playwright -> active again
	code, out = doMCPReq(http.MethodPatch, "/v1/agent/mcp/servers/playwright", `{"enabled":true}`)
	if code != http.StatusOK || out.TotalCount != 2 || !out.Servers[1].Enabled {
		t.Fatalf("re-enable playwright = (%d, %+v)", code, out)
	}

	// Reserved built-in qwegn cannot be disabled or deleted
	if code, _ := doMCPReq(http.MethodPatch, "/v1/agent/mcp/servers/qwegn", `{"enabled":false}`); code != http.StatusBadRequest {
		t.Fatalf("disable qwegn status = %d, want 400", code)
	}
	if code, _ := doMCPReq(http.MethodDelete, "/v1/agent/mcp/servers/qwegn", ""); code != http.StatusBadRequest {
		t.Fatalf("delete qwegn status = %d, want 400", code)
	}

	// Remove playwright -> removed from disk and server list
	code, out = doMCPReq(http.MethodDelete, "/v1/agent/mcp/servers/playwright", "")
	if code != http.StatusOK || len(out.Servers) != 1 || out.TotalCount != 1 {
		t.Fatalf("delete playwright = (%d, %+v)", code, out)
	}
}
