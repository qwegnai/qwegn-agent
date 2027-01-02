package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/engine"
)

// ManageAutomationToolName is the canonical post-prefix tool name for authoring automation drafts.
const ManageAutomationToolName = "manage_automation"

// ManageAutomationToolDef returns the schema for the post-prefix manage_automation tool.
// It intentionally excludes enable and synchronous dry_run actions so humans stay in control.
func ManageAutomationToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        ManageAutomationToolName,
			Description: "Validate, create, update drafts, list, or inspect background automations for the active workspace. Created and edited automations are always saved DISABLED until the human runs a dry-run and enables them in the UI.",
			Parameters: json.RawMessage(`{
  "type": "object",
  "required": ["action"],
  "properties": {
    "action": {
      "type": "string",
      "enum": ["validate", "create", "update_draft", "list", "get"],
      "description": "Draft management or read-only query action. Never enables or executes an automation."
    },
    "automation_id": {
      "type": "string",
      "description": "Automation ID required for update_draft and get."
    },
    "draft": {
      "type": "object",
      "description": "Automation specification for validate, create, or update_draft.",
      "properties": {
        "name": {"type": "string"},
        "trigger_kind": {"type": "string", "enum": ["cron", "interval", "oneshot", "fs_watch", "webhook"]},
        "trigger_config": {"type": "object"},
        "filter_expr": {"type": "string"},
        "preflight_script": {"type": "string"},
        "prompt_template": {"type": "string"},
        "graph_spec": {
          "type": "array",
          "minItems": 1,
          "maxItems": 8,
          "description": "Optional headless execution graph (replaces single-turn prompt when set). No fork allowed; code nodes run inside Seatbelt.",
          "items": {
            "type": "object",
            "required": ["goal"],
            "properties": {
              "node_key": {"type": "string"},
              "role": {"type": "string", "enum": ["research", "coder", "verifier", "challenger", "code"]},
              "goal": {"type": "string"},
              "context": {"type": "string"},
              "command": {"type": "string"},
              "read_only": {"type": "boolean"},
              "timeout_sec": {"type": "integer", "minimum": 1, "maximum": 600},
              "depends_on": {"type": "array", "items": {"type": "string"}},
              "max_steps": {"type": "integer", "minimum": 0},
              "max_attempts": {"type": "integer", "minimum": 1, "maximum": 3},
              "workspace_mode": {"type": "string", "enum": ["inherit", "worktree"]},
              "workspace_from": {"type": "string"},
              "on_fail": {
                "type": "object",
                "required": ["retry_target"],
                "properties": {
                  "retry_target": {"type": "string"},
                  "max_attempts": {"type": "integer", "minimum": 1, "maximum": 3}
                },
                "additionalProperties": false
              },
              "output_schema": {"type": "object"}
            },
            "additionalProperties": false
          }
        },
        "model_id": {"type": "string"},
        "reasoning_effort": {"type": "string"},
        "session_reuse": {"type": "string", "enum": ["per_run", "reuse_automation"]},
        "max_steps": {"type": "integer", "minimum": 1, "maximum": 100},
        "notify_policy": {"type": "string", "enum": ["always", "on_change", "on_error", "silent"]},
        "allow_unscreened_webhook": {"type": "boolean"},
        "grace_ms": {"type": "integer", "minimum": 0},
        "misfire_policy": {"type": "string", "enum": ["run_once", "skip"]}
      }
    }
  },
  "additionalProperties": false
}`),
		},
	}
}

func newManageAutomationTool() Tool {
	return &builtinTool{
		name:            ManageAutomationToolName,
		mutating:        false,
		concurrencySafe: false,
		def:             ManageAutomationToolDef(),
		fn:              executeManageAutomation,
	}
}

func executeManageAutomation(ctx context.Context, env ExecEnv, rawArgs json.RawMessage) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	if env.ManageAutomation == nil {
		return Output{}, errors.New("manage_automation is not available in this session")
	}
	var envelope struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal(rawArgs, &envelope); err != nil {
		return Output{}, fmt.Errorf("%w: invalid JSON arguments: %w", ErrInvalidArgs, err)
	}
	switch strings.ToLower(strings.TrimSpace(envelope.Action)) {
	case "validate", "create", "update_draft", "list", "get":
	default:
		return Output{}, fmt.Errorf("%w: unsupported manage_automation action %q (allowed: validate, create, update_draft, list, get)", ErrInvalidArgs, envelope.Action)
	}
	rawResp, err := env.ManageAutomation(ctx, rawArgs)
	if err != nil {
		return Output{}, err
	}
	return Output{Raw: rawResp}, nil
}
