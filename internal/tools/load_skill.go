package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
)

const (
	maxLoadedSkillOutputBytes = 24 * 1024
	maxReloadedListSkills     = 60
)

// LoadSkillToolDef returns the read-only on-demand skill instruction loader tool definition.
func LoadSkillToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "load_skill",
			Description: "Load the full SKILL.md instructions for an available skill by name before following it, or pass refresh=true to rescan skill directories from disk.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","description":"Exact skill name from available_skills or suggested_global_skills."},"refresh":{"type":"boolean","description":"Rescan skill directories from disk before loading; omit name with refresh=true to list available skills."}},"additionalProperties":false}`),
		},
	}
}

func newLoadSkillTool(catalog *config.SkillCatalog) Tool {
	return &builtinTool{
		name:            "load_skill",
		mutating:        false,
		concurrencySafe: true,
		def:             LoadSkillToolDef(),
		fn: func(ctx context.Context, env ExecEnv, rawArgs json.RawMessage) (Output, error) {
			return executeLoadSkill(ctx, catalog, env, rawArgs)
		},
	}
}

func executeLoadSkill(ctx context.Context, catalog *config.SkillCatalog, env ExecEnv, rawArgs json.RawMessage) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	var args struct {
		Name    string `json:"name"`
		Refresh bool   `json:"refresh"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return Output{ErrorCode: "INVALID_ARGS"}, fmt.Errorf("load_skill: invalid arguments: %w", err)
	}
	name := strings.TrimSpace(args.Name)
	if args.Refresh {
		summary := reloadSkillCatalog(catalog, env.WorkspaceRoot, env.RealHomeDir)
		if env.OnSkillsReloaded != nil {
			env.OnSkillsReloaded(summary)
		}
		if name == "" {
			return Output{Raw: []byte(formatReloadedSkillsList(summary))}, nil
		}
	}
	if name == "" {
		return Output{ErrorCode: "INVALID_ARGS"}, errors.New("load_skill: name must not be empty unless refresh=true")
	}

	var (
		entry config.SkillEntry
		body  string
		err   error
	)
	if catalog != nil {
		entry, body, err = catalog.ReadBody(env.WorkspaceRoot, env.RealHomeDir, name)
	} else {
		entry, body, err = config.ReadSkillBody(env.WorkspaceRoot, env.RealHomeDir, name)
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Output{
				ErrorCode: "SKILL_NOT_FOUND",
				Raw:       []byte(fmt.Sprintf("Skill %q was not found in available skills.", name)),
			}, nil
		}
		return Output{ErrorCode: "READ_FAILED"}, fmt.Errorf("load_skill: read %q: %w", name, err)
	}
	if len(body) > maxLoadedSkillOutputBytes {
		body = body[:maxLoadedSkillOutputBytes] + "\n... (truncated to 24 KiB)"
	}
	formatted := fmt.Sprintf("<skill_instructions name=%q source=%q path=%q>\n%s\n</skill_instructions>", entry.Name, entry.Source, entry.Path, body)
	return Output{Raw: []byte(formatted)}, nil
}

func reloadSkillCatalog(catalog *config.SkillCatalog, workspaceRoot, homeDir string) config.SkillReloadSummary {
	if catalog != nil {
		return catalog.Reload(workspaceRoot, homeDir)
	}
	skills := config.DiscoverSkills(workspaceRoot, homeDir)
	if skills == nil {
		skills = []config.SkillEntry{}
	}
	return config.SkillReloadSummary{
		Skills:   skills,
		Added:    []string{},
		Updated:  []string{},
		Removed:  []string{},
		Total:    len(skills),
		Revision: 1,
	}
}

func formatReloadedSkillsList(summary config.SkillReloadSummary) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<available_skills_reloaded total=\"%d\" revision=\"%d\"", summary.Total, summary.Revision)
	if len(summary.Added) > 0 {
		fmt.Fprintf(&b, " added=%q", strings.Join(summary.Added, ","))
	}
	if len(summary.Updated) > 0 {
		fmt.Fprintf(&b, " updated=%q", strings.Join(summary.Updated, ","))
	}
	if len(summary.Removed) > 0 {
		fmt.Fprintf(&b, " removed=%q", strings.Join(summary.Removed, ","))
	}
	b.WriteString(">\n")
	limit := min(len(summary.Skills), maxReloadedListSkills)
	for _, entry := range summary.Skills[:limit] {
		b.WriteString(config.FormatSkillHeaderLine(entry))
		b.WriteByte('\n')
	}
	if len(summary.Skills) > limit {
		fmt.Fprintf(&b, "... (%d more skills omitted)\n", len(summary.Skills)-limit)
	}
	b.WriteString("</available_skills_reloaded>")
	return b.String()
}
