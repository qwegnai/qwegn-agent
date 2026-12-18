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

const maxLoadedSkillOutputBytes = 24 * 1024

// LoadSkillToolDef returns the read-only on-demand skill instruction loader tool definition.
func LoadSkillToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "load_skill",
			Description: "Load the full SKILL.md instructions for an available skill by name before following it.",
			Parameters:  json.RawMessage(`{"type":"object","required":["name"],"properties":{"name":{"type":"string","description":"Exact skill name from available_skills or suggested_global_skills."}},"additionalProperties":false}`),
		},
	}
}

func newLoadSkillTool() Tool {
	return &builtinTool{
		name:            "load_skill",
		mutating:        false,
		concurrencySafe: true,
		def:             LoadSkillToolDef(),
		fn:              executeLoadSkill,
	}
}

func executeLoadSkill(ctx context.Context, env ExecEnv, rawArgs json.RawMessage) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	var args struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return Output{ErrorCode: "INVALID_ARGS"}, fmt.Errorf("load_skill: invalid arguments: %w", err)
	}
	name := strings.TrimSpace(args.Name)
	if name == "" {
		return Output{ErrorCode: "INVALID_ARGS"}, errors.New("load_skill: name must not be empty")
	}
	entry, body, err := config.ReadSkillBody(env.WorkspaceRoot, env.RealHomeDir, name)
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
