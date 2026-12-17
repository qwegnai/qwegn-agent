package server_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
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

	mcpResp := env.doReq(t, http.MethodGet, "/v1/agent/mcp/servers", "", nil)
	var mcpOut struct {
		Servers    []config.MCPServerStatus `json:"servers"`
		ReadyCount int                      `json:"ready_count"`
	}
	_ = json.NewDecoder(mcpResp.Body).Decode(&mcpOut)
	_ = mcpResp.Body.Close()
	if mcpResp.StatusCode != http.StatusOK || len(mcpOut.Servers) != 1 || mcpOut.ReadyCount != 1 {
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
