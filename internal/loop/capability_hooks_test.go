package loop

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/tools"
)

func TestCapabilityToolDefsExposure(t *testing.T) {
	t.Parallel()
	mgr, _, cfgMgr, sess := newWhiteboxHarness(t, &whiteboxEngine{text: "ok"})
	mgr.SetMCPServersHandler(func(_ context.Context, _, _ string, _ json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"ok":true}`), nil
	})

	settings := cfgMgr.Get()
	rootDefs := mgr.resolveTurnTools(&activeRun{subagentDepth: 0}, sess, settings, turnPromptFlags{})
	if !hasToolDef(rootDefs, tools.ManageMCPServersToolName) || !hasToolDef(rootDefs, tools.ManageSkillsToolName) {
		t.Fatal("expected manage_mcp_servers and manage_skills on interactive root turn")
	}

	autoDefs := mgr.resolveTurnTools(&activeRun{unattended: true}, sess, settings, turnPromptFlags{})
	if hasToolDef(autoDefs, tools.ManageMCPServersToolName) || hasToolDef(autoDefs, tools.ManageSkillsToolName) {
		t.Fatal("expected capability tools omitted on unattended turn")
	}

	subDefs := mgr.resolveTurnTools(&activeRun{subagentDepth: 1}, sess, settings, turnPromptFlags{})
	if hasToolDef(subDefs, tools.ManageMCPServersToolName) || hasToolDef(subDefs, tools.ManageSkillsToolName) {
		t.Fatal("expected capability tools omitted on subagent turn")
	}

	mgr2, _, cfgMgr2, sess2 := newWhiteboxHarness(t, &whiteboxEngine{text: "ok"})
	settings2 := cfgMgr2.Get()
	defs2 := mgr2.resolveTurnTools(&activeRun{subagentDepth: 0}, sess2, settings2, turnPromptFlags{})
	if hasToolDef(defs2, tools.ManageMCPServersToolName) {
		t.Fatal("expected manage_mcp_servers omitted without handler")
	}
	if !hasToolDef(defs2, tools.ManageSkillsToolName) {
		t.Fatal("expected manage_skills exposed without server handler")
	}
}
