package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

const (
	maxDelegateTasks        = 8
	maxDelegateGoalChars    = 4000
	maxDelegateContextChars = 8000
	// defaultDelegateMaxSteps 0 means subagents run unbounded until their goal is
	// complete (or the repeated-tool-error circuit breaker stops the child turn).
	defaultDelegateMaxSteps  = 0
	maxDelegateNodeKeyLength = 64
)

type delegateTaskArgs struct {
	Action     string               `json:"action"`
	Group      string               `json:"group"`
	NodeKey    string               `json:"node_key"`
	Wait       *bool                `json:"wait"`
	Tasks      []delegateTaskInSpec `json:"tasks"`
	SubagentID string               `json:"subagent_id"`
	Message    string               `json:"message"`
	Force      bool                 `json:"force"`
}

type delegateTaskOnFailInSpec struct {
	RetryTarget string `json:"retry_target"`
	MaxAttempts int    `json:"max_attempts"`
}

type delegateTaskInSpec struct {
	ID            string                    `json:"id"`
	Goal          string                    `json:"goal"`
	Context       string                    `json:"context"`
	Role          string                    `json:"role"`
	Command       string                    `json:"command"`
	ReadOnly      *bool                     `json:"read_only"`
	TimeoutSec    int                       `json:"timeout_sec"`
	DependsOn     []string                  `json:"depends_on"`
	MaxSteps      int                       `json:"max_steps"`
	MaxAttempts   int                       `json:"max_attempts"`
	Workspace     string                    `json:"workspace"`
	WorkspaceFrom string                    `json:"workspace_from"`
	Fork          bool                      `json:"fork"`
	OnFail        *delegateTaskOnFailInSpec `json:"on_fail"`
	OutputSchema  json.RawMessage           `json:"output_schema"`
}

func delegateTaskToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "delegate_task",
			Description: "Delegate isolated subagent tasks or a DAG (research/coder/verifier/challenger/code) with optional CoW worktrees, workspace_from binding, read-only Seatbelt code gates, bounded on_fail coder retries, Radix KV fork, and JSON output_schema; or list, stop, continue, steer, retry_branch, merge, and discard runs.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"action":{"type":"string","enum":["spawn","list","stop","continue","steer","retry_branch","merge","discard"],"description":"Lifecycle action (default 'spawn')"},"group":{"type":"string","description":"Optional batch/group identifier for barrier join, filtering, or retry_branch"},"node_key":{"type":"string","description":"Target node key for retry_branch when subagent_id is omitted"},"wait":{"type":"boolean","description":"Wait synchronously until spawned tasks finish (default true)"},"tasks":{"type":"array","minItems":1,"maxItems":8,"items":{"type":"object","required":["goal"],"properties":{"id":{"type":"string","description":"Unique node key within batch for depends_on/workspace_from/on_fail edges"},"goal":{"type":"string","description":"Concrete objective and deliverable"},"context":{"type":"string","description":"Focused background facts passed to child"},"role":{"type":"string","enum":["research","coder","verifier","challenger","code"],"description":"research (default, read-only), verifier (read-only defect audit), challenger (read-only assumption falsification), coder, or code (zero-token Seatbelt shell check)"},"command":{"type":"string","description":"Shell command for role='code' nodes (1..4096 chars)"},"read_only":{"type":"boolean","description":"For role='code': deny workspace writes (default true; caches stay in SCRATCH_ENV)"},"timeout_sec":{"type":"integer","minimum":1,"maximum":600,"description":"For role='code': command timeout in seconds (default 120)"},"depends_on":{"type":"array","items":{"type":"string"},"description":"Upstream task ids in this batch that must succeed first"},"max_steps":{"type":"integer","minimum":0,"description":"Optional step cap for LLM child agent; 0 or omitted means unbounded"},"max_attempts":{"type":"integer","minimum":1,"maximum":3,"description":"For role='coder': total attempts allowed under on_fail correction loops (default 1, max 3)"},"workspace":{"type":"string","enum":["inherit","worktree"],"description":"inherit (shared) or worktree (isolated CoW clone for parallel coders)"},"workspace_from":{"type":"string","description":"For code/verifier/challenger: upstream node key whose worktree to inspect (auto-binds single direct worktree coder)"},"fork":{"type":"boolean","description":"Clone parent active conversation and CacheSalt to maximize Radix KV prefix reuse"},"on_fail":{"type":"object","required":["retry_target"],"properties":{"retry_target":{"type":"string","description":"Upstream coder node key to retry on failed_verification"},"max_attempts":{"type":"integer","minimum":1,"maximum":3,"description":"Optional retry ceiling (capped by target coder max_attempts)"}},"additionalProperties":false},"output_schema":{"type":"object","description":"Optional JSON Schema enforced on child completion (auto-injected with boolean passed for verifier+on_fail)"}},"additionalProperties":false}},"subagent_id":{"type":"string","description":"Target subagent run ID for stop, continue, steer, retry_branch, merge, or discard"},"message":{"type":"string","description":"Follow-up instruction for continue or live steer"},"force":{"type":"boolean","description":"Overwrite parent workspace conflicts during merge"}},"additionalProperties":false}`),
		},
	}
}

func newDelegateTaskTool() Tool {
	return &builtinTool{
		name:     "delegate_task",
		mutating: false,
		def:      delegateTaskToolDef(),
		fn:       executeDelegateTask,
	}
}

func executeDelegateTask(ctx context.Context, env ExecEnv, rawArgs json.RawMessage) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	var args delegateTaskArgs
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return Output{}, err
	}
	if env.DelegateTask == nil {
		return Output{}, errors.New("delegate_task: subagent coordinator unavailable in this environment")
	}

	req, err := normalizeDelegateRequest(args)
	if err != nil {
		return Output{}, err
	}
	res, err := env.DelegateTask(ctx, req)
	if err != nil {
		return Output{}, err
	}
	encoded, err := json.Marshal(res)
	if err != nil {
		return Output{}, err
	}
	return Output{Raw: encoded}, nil
}

func normalizeDelegateRequest(args delegateTaskArgs) (DelegateTaskRequest, error) {
	action := strings.ToLower(strings.TrimSpace(args.Action))
	if action == "" {
		action = "spawn"
	}
	req := DelegateTaskRequest{
		Action:     action,
		GroupID:    strings.TrimSpace(args.Group),
		NodeKey:    strings.TrimSpace(args.NodeKey),
		Wait:       args.Wait == nil || *args.Wait,
		SubagentID: strings.TrimSpace(args.SubagentID),
		Message:    strings.TrimSpace(args.Message),
		Force:      args.Force,
	}

	switch action {
	case "spawn":
		specs, err := normalizeTaskSpecs(args.Tasks)
		if err != nil {
			return DelegateTaskRequest{}, err
		}
		req.Tasks = specs
		return req, nil
	default:
		if err := validateDelegateActionTarget(req); err != nil {
			return DelegateTaskRequest{}, err
		}
		return req, nil
	}
}

func validateDelegateActionTarget(req DelegateTaskRequest) error {
	switch req.Action {
	case "list":
		return nil
	case "stop":
		return requireNonEmpty(req.SubagentID != "" || req.GroupID != "", "stop requires subagent_id or group")
	case "continue", "steer":
		return requireNonEmpty(req.SubagentID != "" && req.Message != "", req.Action+" requires subagent_id and non-empty message")
	case "retry_branch":
		return requireNonEmpty(req.SubagentID != "" || (req.GroupID != "" && req.NodeKey != ""), "retry_branch requires subagent_id or (group and node_key)")
	case "merge", "discard":
		return requireNonEmpty(req.SubagentID != "", req.Action+" requires subagent_id")
	default:
		return fmt.Errorf("%w: unsupported delegate_task action %q", ErrInvalidArgs, req.Action)
	}
}

func requireNonEmpty(ok bool, msg string) error {
	if !ok {
		return fmt.Errorf("%w: %s", ErrInvalidArgs, msg)
	}
	return nil
}

func normalizeTaskSpecs(raw []delegateTaskInSpec) ([]DelegateTaskSpec, error) {
	if len(raw) == 0 || len(raw) > maxDelegateTasks {
		return nil, fmt.Errorf("%w: spawn requires 1..%d tasks", ErrInvalidArgs, maxDelegateTasks)
	}
	graphSpecs := make([]store.GraphNodeSpec, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for i, in := range raw {
		gs, err := normalizeOneGraphSpec(i, in, seen)
		if err != nil {
			return nil, err
		}
		graphSpecs = append(graphSpecs, gs)
	}
	if _, err := store.ValidateGraphSpecs(graphSpecs); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArgs, err)
	}
	specs := make([]DelegateTaskSpec, 0, len(graphSpecs))
	for _, gs := range graphSpecs {
		specs = append(specs, DelegateTaskSpec{
			NodeKey:       gs.NodeKey,
			Goal:          gs.Goal,
			Context:       gs.Context,
			Role:          gs.Role,
			Command:       gs.Command,
			ReadOnly:      gs.ReadOnly,
			TimeoutSec:    gs.TimeoutSec,
			DependsOn:     gs.DependsOn,
			MaxSteps:      gs.MaxSteps,
			MaxAttempts:   gs.MaxAttempts,
			WorkspaceMode: gs.WorkspaceMode,
			WorkspaceFrom: gs.WorkspaceFrom,
			Fork:          gs.Fork,
			OnFail:        gs.OnFail,
			OutputSchema:  gs.OutputSchema,
		})
	}
	return specs, nil
}

func normalizeOneGraphSpec(idx int, in delegateTaskInSpec, seen map[string]struct{}) (store.GraphNodeSpec, error) {
	key := strings.TrimSpace(in.ID)
	if key == "" {
		key = fmt.Sprintf("task_%d", idx+1)
	}
	if utf8.RuneCountInString(key) > maxDelegateNodeKeyLength {
		return store.GraphNodeSpec{}, fmt.Errorf("%w: task[%d].id exceeds %d chars", ErrInvalidArgs, idx, maxDelegateNodeKeyLength)
	}
	if _, dup := seen[key]; dup {
		return store.GraphNodeSpec{}, fmt.Errorf("%w: duplicate task id %q", ErrInvalidArgs, key)
	}
	seen[key] = struct{}{}

	goal := strings.TrimSpace(in.Goal)
	if goal == "" || utf8.RuneCountInString(goal) > maxDelegateGoalChars {
		return store.GraphNodeSpec{}, fmt.Errorf("%w: task %q goal must be 1..%d chars", ErrInvalidArgs, key, maxDelegateGoalChars)
	}
	ctxText := strings.TrimSpace(in.Context)
	if utf8.RuneCountInString(ctxText) > maxDelegateContextChars {
		return store.GraphNodeSpec{}, fmt.Errorf("%w: task %q context exceeds %d chars", ErrInvalidArgs, key, maxDelegateContextChars)
	}

	role, wsMode, err := normalizeTaskRoleAndWorkspace(key, in.Role, in.Workspace)
	if err != nil {
		return store.GraphNodeSpec{}, err
	}
	if err := ValidateSchemaDefinition(in.OutputSchema); err != nil {
		return store.GraphNodeSpec{}, err
	}

	steps := in.MaxSteps
	if steps <= 0 {
		steps = defaultDelegateMaxSteps
	}
	var onFail *store.OnFailSpec
	if in.OnFail != nil {
		onFail = &store.OnFailSpec{
			RetryTarget: in.OnFail.RetryTarget,
			MaxAttempts: in.OnFail.MaxAttempts,
		}
	}
	return store.GraphNodeSpec{
		NodeKey:       key,
		Goal:          goal,
		Context:       ctxText,
		Role:          role,
		Command:       in.Command,
		ReadOnly:      in.ReadOnly,
		TimeoutSec:    in.TimeoutSec,
		DependsOn:     dedupeNonEmptyStrings(in.DependsOn),
		MaxSteps:      steps,
		MaxAttempts:   in.MaxAttempts,
		WorkspaceMode: wsMode,
		WorkspaceFrom: in.WorkspaceFrom,
		Fork:          in.Fork,
		OnFail:        onFail,
		OutputSchema:  in.OutputSchema,
	}, nil
}

func normalizeTaskRoleAndWorkspace(key, roleRaw, wsRaw string) (store.AgentRole, string, error) {
	role := store.AgentRole(strings.ToLower(strings.TrimSpace(roleRaw)))
	if role == "" {
		role = store.AgentRoleResearch
	}
	if !role.Valid() {
		return "", "", fmt.Errorf("%w: task %q invalid role %q", ErrInvalidArgs, key, roleRaw)
	}

	wsMode := strings.ToLower(strings.TrimSpace(wsRaw))
	if wsMode == "" {
		wsMode = "inherit"
	}
	if wsMode != "inherit" && wsMode != "worktree" {
		return "", "", fmt.Errorf("%w: workspace=%q must be 'inherit' or 'worktree'", ErrInvalidArgs, wsRaw)
	}
	return role, wsMode, nil
}

func dedupeNonEmptyStrings(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, raw := range in {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; !ok {
			seen[trimmed] = struct{}{}
			out = append(out, trimmed)
		}
	}
	return out
}
