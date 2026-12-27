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
	Wait       *bool                `json:"wait"`
	Tasks      []delegateTaskInSpec `json:"tasks"`
	SubagentID string               `json:"subagent_id"`
	Message    string               `json:"message"`
	Force      bool                 `json:"force"`
}

type delegateTaskInSpec struct {
	ID           string          `json:"id"`
	Goal         string          `json:"goal"`
	Context      string          `json:"context"`
	Role         string          `json:"role"`
	DependsOn    []string        `json:"depends_on"`
	MaxSteps     int             `json:"max_steps"`
	Workspace    string          `json:"workspace"`
	Fork         bool            `json:"fork"`
	OutputSchema json.RawMessage `json:"output_schema"`
}

func delegateTaskToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "delegate_task",
			Description: "Delegate isolated subagent tasks or a sequential/parallel DAG (research/coder/verifier/challenger) with optional isolated worktree clones, Radix KV fork, and JSON output_schema; or list, stop, continue, steer, merge, and discard subagents.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"action":{"type":"string","enum":["spawn","list","stop","continue","steer","merge","discard"],"description":"Lifecycle action (default 'spawn')"},"group":{"type":"string","description":"Optional batch/group identifier for barrier join or filtering"},"wait":{"type":"boolean","description":"Wait synchronously until spawned tasks finish (default true)"},"tasks":{"type":"array","minItems":1,"maxItems":8,"items":{"type":"object","required":["goal"],"properties":{"id":{"type":"string","description":"Unique node key within batch for depends_on edges"},"goal":{"type":"string","description":"Concrete objective and deliverable"},"context":{"type":"string","description":"Focused background facts passed to child"},"role":{"type":"string","enum":["research","coder","verifier","challenger"],"description":"research (default, read-only), verifier (read-only defect audit), challenger (read-only assumption falsification & simpler/distinct design alternatives), or coder"},"depends_on":{"type":"array","items":{"type":"string"},"description":"Upstream task ids in this batch that must succeed first"},"max_steps":{"type":"integer","minimum":0,"description":"Optional step cap for the child agent; 0 or omitted means unbounded (run until the goal is complete)"},"workspace":{"type":"string","enum":["inherit","worktree"],"description":"inherit (shared read-only or sequential coder) or worktree (isolated CoW clone allowing parallel coders)"},"fork":{"type":"boolean","description":"Clone parent active conversation and CacheSalt to maximize Radix KV prefix reuse"},"output_schema":{"type":"object","description":"Optional JSON Schema enforced on child completion (with 1 bounded retry)"}},"additionalProperties":false}},"subagent_id":{"type":"string","description":"Target subagent run ID for stop, continue, steer, merge, or discard"},"message":{"type":"string","description":"Follow-up instruction for continue or live steer"},"force":{"type":"boolean","description":"Overwrite parent workspace conflicts during merge"}},"additionalProperties":false}`),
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
		if req.SubagentID == "" && req.GroupID == "" {
			return fmt.Errorf("%w: stop requires subagent_id or group", ErrInvalidArgs)
		}
		return nil
	case "continue", "steer":
		if req.SubagentID == "" || req.Message == "" {
			return fmt.Errorf("%w: %s requires subagent_id and non-empty message", ErrInvalidArgs, req.Action)
		}
		return nil
	case "merge", "discard":
		if req.SubagentID == "" {
			return fmt.Errorf("%w: %s requires subagent_id", ErrInvalidArgs, req.Action)
		}
		return nil
	default:
		return fmt.Errorf("%w: unsupported delegate_task action %q", ErrInvalidArgs, req.Action)
	}
}

func normalizeTaskSpecs(raw []delegateTaskInSpec) ([]DelegateTaskSpec, error) {
	if len(raw) == 0 || len(raw) > maxDelegateTasks {
		return nil, fmt.Errorf("%w: spawn requires 1..%d tasks", ErrInvalidArgs, maxDelegateTasks)
	}
	specs := make([]DelegateTaskSpec, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for i, in := range raw {
		spec, err := normalizeOneTaskSpec(i, in, seen)
		if err != nil {
			return nil, err
		}
		specs = append(specs, spec)
	}
	order, err := validateTaskGraphDAG(specs)
	if err != nil {
		return nil, err
	}
	if err := checkSequentialCoders(specs); err != nil {
		return nil, err
	}
	// Preserve canonical topological order for downstream inspection while retaining dependencies.
	_ = order
	return specs, nil
}

func normalizeOneTaskSpec(idx int, in delegateTaskInSpec, seen map[string]struct{}) (DelegateTaskSpec, error) {
	key := strings.TrimSpace(in.ID)
	if key == "" {
		key = fmt.Sprintf("task_%d", idx+1)
	}
	if utf8.RuneCountInString(key) > maxDelegateNodeKeyLength {
		return DelegateTaskSpec{}, fmt.Errorf("%w: task[%d].id exceeds %d chars", ErrInvalidArgs, idx, maxDelegateNodeKeyLength)
	}
	if _, dup := seen[key]; dup {
		return DelegateTaskSpec{}, fmt.Errorf("%w: duplicate task id %q", ErrInvalidArgs, key)
	}
	seen[key] = struct{}{}

	goal := strings.TrimSpace(in.Goal)
	if goal == "" || utf8.RuneCountInString(goal) > maxDelegateGoalChars {
		return DelegateTaskSpec{}, fmt.Errorf("%w: task %q goal must be 1..%d chars", ErrInvalidArgs, key, maxDelegateGoalChars)
	}
	ctxText := strings.TrimSpace(in.Context)
	if utf8.RuneCountInString(ctxText) > maxDelegateContextChars {
		return DelegateTaskSpec{}, fmt.Errorf("%w: task %q context exceeds %d chars", ErrInvalidArgs, key, maxDelegateContextChars)
	}

	role, wsMode, err := normalizeTaskRoleAndWorkspace(key, in.Role, in.Workspace)
	if err != nil {
		return DelegateTaskSpec{}, err
	}
	if err := ValidateSchemaDefinition(in.OutputSchema); err != nil {
		return DelegateTaskSpec{}, err
	}

	steps := in.MaxSteps
	if steps <= 0 {
		steps = defaultDelegateMaxSteps
	}

	deps := dedupeNonEmptyStrings(in.DependsOn)
	return DelegateTaskSpec{
		NodeKey:       key,
		Goal:          goal,
		Context:       ctxText,
		Role:          role,
		DependsOn:     deps,
		MaxSteps:      steps,
		WorkspaceMode: wsMode,
		Fork:          in.Fork,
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

func validateTaskGraphDAG(specs []DelegateTaskSpec) ([]string, error) {
	byKey := make(map[string]DelegateTaskSpec, len(specs))
	inDegree := make(map[string]int, len(specs))
	adj := make(map[string][]string, len(specs))
	for _, s := range specs {
		byKey[s.NodeKey] = s
		inDegree[s.NodeKey] = 0
	}
	for _, s := range specs {
		for _, dep := range s.DependsOn {
			if dep == s.NodeKey {
				return nil, fmt.Errorf("%w: task %q cannot depend on itself", ErrInvalidArgs, s.NodeKey)
			}
			if _, ok := byKey[dep]; !ok {
				return nil, fmt.Errorf("%w: task %q depends_on unknown task %q", ErrInvalidArgs, s.NodeKey, dep)
			}
			adj[dep] = append(adj[dep], s.NodeKey)
			inDegree[s.NodeKey]++
		}
	}

	queue := make([]string, 0, len(specs))
	for _, s := range specs {
		if inDegree[s.NodeKey] == 0 {
			queue = append(queue, s.NodeKey)
		}
	}
	order := make([]string, 0, len(specs))
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		order = append(order, cur)
		for _, nxt := range adj[cur] {
			inDegree[nxt]--
			if inDegree[nxt] == 0 {
				queue = append(queue, nxt)
			}
		}
	}
	if len(order) != len(specs) {
		return nil, fmt.Errorf("%w: cycle detected in task depends_on graph", ErrInvalidArgs)
	}
	return order, nil
}

func checkSequentialCoders(specs []DelegateTaskSpec) error {
	var coders []DelegateTaskSpec
	depsByKey := make(map[string][]string, len(specs))
	for _, s := range specs {
		depsByKey[s.NodeKey] = s.DependsOn
		if s.Role == store.AgentRoleCoder {
			coders = append(coders, s)
		}
	}
	if len(coders) <= 1 {
		return nil
	}
	for i := range coders {
		for j := i + 1; j < len(coders); j++ {
			a, b := coders[i], coders[j]
			if a.WorkspaceMode == "worktree" && b.WorkspaceMode == "worktree" {
				continue
			}
			if !dependsTransitively(depsByKey, a.NodeKey, b.NodeKey) && !dependsTransitively(depsByKey, b.NodeKey, a.NodeKey) {
				return fmt.Errorf("%w: parallel coder tasks (%q, %q) require depends_on ordering unless both use workspace='worktree'", ErrInvalidArgs, a.NodeKey, b.NodeKey)
			}
		}
	}
	return nil
}

func dependsTransitively(depsByKey map[string][]string, target, ancestor string) bool {
	visited := make(map[string]struct{})
	stack := append([]string(nil), depsByKey[target]...)
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if cur == ancestor {
			return true
		}
		if _, seen := visited[cur]; seen {
			continue
		}
		visited[cur] = struct{}{}
		stack = append(stack, depsByKey[cur]...)
	}
	return false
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
