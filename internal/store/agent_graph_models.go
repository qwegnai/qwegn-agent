package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	// EdgeKindDependsOn marks a forward execution dependency edge.
	EdgeKindDependsOn = "depends_on"
	// EdgeKindOnFail marks a bounded correction back-edge to a coder ancestor.
	EdgeKindOnFail = "on_fail"

	// MaxGraphAttempts bounds retries on a coder node or on_fail edge.
	MaxGraphAttempts = 3
	// DefaultCodeNodeTimeoutSec is the default timeout for role='code' nodes.
	DefaultCodeNodeTimeoutSec = 120
	// MaxCodeNodeTimeoutSec is the maximum timeout for role='code' nodes.
	MaxCodeNodeTimeoutSec = 600
	// MaxCodeNodeCommandChars caps role='code' command length.
	MaxCodeNodeCommandChars = 4096
	// MaxGraphNodes caps total nodes in a headless automation graph.
	MaxGraphNodes = 8
	// MaxGraphGoalChars caps node goal length in a headless automation graph.
	MaxGraphGoalChars = 4000
	// MaxGraphContextChars caps node context length in a headless automation graph.
	MaxGraphContextChars = 8000
)

// ErrInvalidGraph reports an invalid execution graph spec or edge configuration.
var ErrInvalidGraph = errors.New("store: invalid execution graph")

// AgentFailureClass classifies terminal failures on agent_runs.
type AgentFailureClass string

const (
	FailureClassNone            AgentFailureClass = ""
	FailureClassBlockedEnv      AgentFailureClass = "blocked_env"
	FailureClassBlockedPolicy   AgentFailureClass = "blocked_policy"
	FailureClassVerification    AgentFailureClass = "failed_verification"
	FailureClassBudgetExhausted AgentFailureClass = "budget_exhausted"
)

// Valid reports whether c is a supported AgentFailureClass.
func (c AgentFailureClass) Valid() bool {
	switch c {
	case FailureClassNone,
		FailureClassBlockedEnv,
		FailureClassBlockedPolicy,
		FailureClassVerification,
		FailureClassBudgetExhausted:
		return true
	default:
		return false
	}
}

// OnFailSpec configures a bounded correction edge back to a coder ancestor.
type OnFailSpec struct {
	RetryTarget string `json:"retry_target"`
	MaxAttempts int    `json:"max_attempts,omitempty"`
}

// AgentRunAttempt archives one completed attempt of an agent_runs row in attempts_json.
type AgentRunAttempt struct {
	Attempt       int               `json:"attempt"`
	Status        AgentRunStatus    `json:"status"`
	FailureClass  AgentFailureClass `json:"failure_class,omitempty"`
	ErrorText     string            `json:"error_text,omitempty"`
	OutputSummary string            `json:"output_summary,omitempty"`
	OutputBlobID  string            `json:"output_blob_id,omitempty"`
	StepsUsed     int               `json:"steps_used"`
	TokensInput   int               `json:"tokens_input"`
	TokensOutput  int               `json:"tokens_output"`
	FinishedAtMS  int64             `json:"finished_at_ms"`
}

// GraphNodeSpec is the canonical normalized node definition persisted in agent_runs.spec_json.
// Never store resolved secrets, env maps, or volatile permission grants in this struct.
type GraphNodeSpec struct {
	NodeKey       string          `json:"node_key"`
	Role          AgentRole       `json:"role"`
	Goal          string          `json:"goal"`
	Context       string          `json:"context,omitempty"`
	Command       string          `json:"command,omitempty"`
	ReadOnly      *bool           `json:"read_only,omitempty"`
	TimeoutSec    int             `json:"timeout_sec,omitempty"`
	WorkspaceMode string          `json:"workspace_mode,omitempty"`
	WorkspaceFrom string          `json:"workspace_from,omitempty"`
	DependsOn     []string        `json:"depends_on,omitempty"`
	Fork          bool            `json:"fork,omitempty"`
	MaxSteps      int             `json:"max_steps,omitempty"`
	MaxAttempts   int             `json:"max_attempts,omitempty"`
	OnFail        *OnFailSpec     `json:"on_fail,omitempty"`
	OutputSchema  json.RawMessage `json:"output_schema,omitempty"`
}

// IsReadOnlyCode reports whether a role='code' node runs with ReadOnlyWorkspace SBPL (default true).
func (s GraphNodeSpec) IsReadOnlyCode() bool {
	return s.ReadOnly == nil || *s.ReadOnly
}

// DefaultVerifierVerdictSchema returns the default JSON Schema injected for verifier nodes with on_fail.
func DefaultVerifierVerdictSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["passed"],"properties":{"passed":{"type":"boolean"},"defects":{"type":"array","items":{"type":"string"}},"summary":{"type":"string"}},"additionalProperties":true}`)
}

// ValidateVerifierPassedSchema ensures rawSchema requires a boolean "passed" property.
func ValidateVerifierPassedSchema(rawSchema json.RawMessage) error {
	trimmed := bytes.TrimSpace(rawSchema)
	if len(trimmed) == 0 {
		return fmt.Errorf("%w: verifier with on_fail requires output_schema with boolean 'passed'", ErrInvalidGraph)
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return fmt.Errorf("%w: verifier output_schema must be a JSON object", ErrInvalidGraph)
	}
	props, ok := obj["properties"].(map[string]any)
	if !ok {
		return fmt.Errorf("%w: verifier output_schema with on_fail must define properties.passed as boolean", ErrInvalidGraph)
	}
	passedDef, ok := props["passed"].(map[string]any)
	if !ok {
		return fmt.Errorf("%w: verifier output_schema with on_fail must define properties.passed as boolean", ErrInvalidGraph)
	}
	if typ, _ := passedDef["type"].(string); typ != "boolean" {
		return fmt.Errorf("%w: verifier output_schema properties.passed.type must be 'boolean'", ErrInvalidGraph)
	}
	reqRaw, ok := obj["required"].([]any)
	if !ok {
		return fmt.Errorf("%w: verifier output_schema with on_fail must list 'passed' in required", ErrInvalidGraph)
	}
	for _, item := range reqRaw {
		if s, ok := item.(string); ok && s == "passed" {
			return nil
		}
	}
	return fmt.Errorf("%w: verifier output_schema with on_fail must list 'passed' in required", ErrInvalidGraph)
}

// ValidateGraphSpecs normalizes defaults (code timeout, verifier schema, auto workspace_from)
// and validates acyclic depends_on, role constraints, workspace_from, on_fail, and mutator ordering.
// It returns the canonical topological order of node keys.
func ValidateGraphSpecs(specs []GraphNodeSpec) ([]string, error) {
	if len(specs) == 0 {
		return nil, fmt.Errorf("%w: graph requires at least one node", ErrInvalidGraph)
	}
	byKey, err := indexAndCheckNodeSpecs(specs)
	if err != nil {
		return nil, err
	}
	order, depsByKey, err := topoSortGraphSpecs(specs, byKey)
	if err != nil {
		return nil, err
	}
	if err := validateWorkspaceFromAndOnFail(specs, byKey, depsByKey); err != nil {
		return nil, err
	}
	if err := CheckMutatorSerialization(specs); err != nil {
		return nil, err
	}
	return order, nil
}

func indexAndCheckNodeSpecs(specs []GraphNodeSpec) (map[string]int, error) {
	byKey := make(map[string]int, len(specs))
	for i := range specs {
		s := &specs[i]
		if s.NodeKey == "" {
			return nil, fmt.Errorf("%w: node[%d] missing node_key", ErrInvalidGraph, i)
		}
		if _, dup := byKey[s.NodeKey]; dup {
			return nil, fmt.Errorf("%w: duplicate task id %q", ErrInvalidGraph, s.NodeKey)
		}
		if !s.Role.Valid() {
			return nil, fmt.Errorf("%w: task %q invalid role %q", ErrInvalidGraph, s.NodeKey, s.Role)
		}
		if s.WorkspaceMode == "" {
			s.WorkspaceMode = "inherit"
		}
		if s.WorkspaceMode != "inherit" && s.WorkspaceMode != "worktree" {
			return nil, fmt.Errorf("%w: workspace=%q must be 'inherit' or 'worktree'", ErrInvalidGraph, s.WorkspaceMode)
		}
		if s.MaxAttempts < 0 || s.MaxAttempts > MaxGraphAttempts {
			return nil, fmt.Errorf("%w: task %q max_attempts must be 1..%d", ErrInvalidGraph, s.NodeKey, MaxGraphAttempts)
		}
		if s.MaxAttempts > 1 && s.Role != AgentRoleCoder {
			return nil, fmt.Errorf("%w: task %q max_attempts > 1 is only valid for role='coder'", ErrInvalidGraph, s.NodeKey)
		}
		if err := validateCodeFields(s); err != nil {
			return nil, err
		}
		byKey[s.NodeKey] = i
	}
	return byKey, nil
}

func validateCodeFields(s *GraphNodeSpec) error {
	if s.Role == AgentRoleCode {
		cmd := strings.TrimSpace(s.Command)
		if cmd == "" || utf8.RuneCountInString(cmd) > MaxCodeNodeCommandChars {
			return fmt.Errorf("%w: code task %q requires command (1..%d chars)", ErrInvalidGraph, s.NodeKey, MaxCodeNodeCommandChars)
		}
		s.Command = cmd
		if s.Fork {
			return fmt.Errorf("%w: code task %q cannot set fork=true", ErrInvalidGraph, s.NodeKey)
		}
		if s.WorkspaceMode == "worktree" {
			return fmt.Errorf("%w: code task %q cannot set workspace='worktree'; use workspace_from instead", ErrInvalidGraph, s.NodeKey)
		}
		if s.TimeoutSec == 0 {
			s.TimeoutSec = DefaultCodeNodeTimeoutSec
		}
		if s.TimeoutSec < 1 || s.TimeoutSec > MaxCodeNodeTimeoutSec {
			return fmt.Errorf("%w: code task %q timeout_sec must be 1..%d", ErrInvalidGraph, s.NodeKey, MaxCodeNodeTimeoutSec)
		}
		return nil
	}
	if strings.TrimSpace(s.Command) != "" {
		return fmt.Errorf("%w: task %q command is only valid for role='code'", ErrInvalidGraph, s.NodeKey)
	}
	if s.ReadOnly != nil {
		return fmt.Errorf("%w: task %q read_only is only valid for role='code'", ErrInvalidGraph, s.NodeKey)
	}
	if s.TimeoutSec != 0 {
		return fmt.Errorf("%w: task %q timeout_sec is only valid for role='code'", ErrInvalidGraph, s.NodeKey)
	}
	return nil
}

func topoSortGraphSpecs(specs []GraphNodeSpec, byKey map[string]int) ([]string, map[string][]string, error) {
	inDegree := make(map[string]int, len(specs))
	adj := make(map[string][]string, len(specs))
	depsByKey := make(map[string][]string, len(specs))
	for _, s := range specs {
		inDegree[s.NodeKey] = 0
		depsByKey[s.NodeKey] = s.DependsOn
	}
	for _, s := range specs {
		for _, dep := range s.DependsOn {
			if dep == s.NodeKey {
				return nil, nil, fmt.Errorf("%w: task %q cannot depend on itself", ErrInvalidGraph, s.NodeKey)
			}
			if _, ok := byKey[dep]; !ok {
				return nil, nil, fmt.Errorf("%w: task %q depends_on unknown task %q", ErrInvalidGraph, s.NodeKey, dep)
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
		return nil, nil, fmt.Errorf("%w: cycle detected in task depends_on graph", ErrInvalidGraph)
	}
	return order, depsByKey, nil
}

func validateWorkspaceFromAndOnFail(specs []GraphNodeSpec, byKey map[string]int, depsByKey map[string][]string) error {
	for i := range specs {
		s := &specs[i]
		if err := resolveNodeWorkspaceFrom(s, specs, byKey, depsByKey); err != nil {
			return err
		}
		if err := validateNodeOnFail(s, specs, byKey, depsByKey); err != nil {
			return err
		}
	}
	return nil
}

func resolveNodeWorkspaceFrom(s *GraphNodeSpec, specs []GraphNodeSpec, byKey map[string]int, depsByKey map[string][]string) error {
	allowsFrom := s.Role == AgentRoleCode || s.Role == AgentRoleVerifier || s.Role == AgentRoleChallenger
	s.WorkspaceFrom = strings.TrimSpace(s.WorkspaceFrom)
	if s.WorkspaceFrom != "" {
		if !allowsFrom {
			return fmt.Errorf("%w: task %q role=%q cannot set workspace_from", ErrInvalidGraph, s.NodeKey, s.Role)
		}
		targetIdx, ok := byKey[s.WorkspaceFrom]
		if !ok {
			return fmt.Errorf("%w: task %q workspace_from unknown task %q", ErrInvalidGraph, s.NodeKey, s.WorkspaceFrom)
		}
		target := specs[targetIdx]
		if target.Role != AgentRoleCoder || target.WorkspaceMode != "worktree" {
			return fmt.Errorf("%w: task %q workspace_from %q must target a role='coder' node with workspace='worktree'", ErrInvalidGraph, s.NodeKey, s.WorkspaceFrom)
		}
		if !DependsTransitively(depsByKey, s.NodeKey, s.WorkspaceFrom) {
			return fmt.Errorf("%w: task %q workspace_from %q must be a depends_on ancestor", ErrInvalidGraph, s.NodeKey, s.WorkspaceFrom)
		}
		return nil
	}
	if !allowsFrom {
		return nil
	}
	worktreeAncestors := collectTransitiveWorktreeCoders(s.NodeKey, specs, byKey, depsByKey)
	if len(worktreeAncestors) > 1 {
		return fmt.Errorf("%w: task %q depends on multiple worktree coders (%s); specify workspace_from explicitly or split", ErrInvalidGraph, s.NodeKey, strings.Join(worktreeAncestors, ", "))
	}
	if len(worktreeAncestors) == 1 {
		s.WorkspaceFrom = worktreeAncestors[0]
	}
	return nil
}

func collectTransitiveWorktreeCoders(nodeKey string, specs []GraphNodeSpec, byKey map[string]int, depsByKey map[string][]string) []string {
	var out []string
	visited := make(map[string]struct{})
	stack := append([]string(nil), depsByKey[nodeKey]...)
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if _, seen := visited[cur]; seen {
			continue
		}
		visited[cur] = struct{}{}
		if idx, ok := byKey[cur]; ok {
			up := specs[idx]
			if up.Role == AgentRoleCoder && up.WorkspaceMode == "worktree" && !slices.Contains(out, up.NodeKey) {
				out = append(out, up.NodeKey)
			}
		}
		stack = append(stack, depsByKey[cur]...)
	}
	return out
}

func promoteOnFailAttempts(s, target *GraphNodeSpec) error {
	if s.OnFail.MaxAttempts < 0 || s.OnFail.MaxAttempts > MaxGraphAttempts {
		return fmt.Errorf("%w: task %q on_fail.max_attempts must be 1..%d", ErrInvalidGraph, s.NodeKey, MaxGraphAttempts)
	}
	switch {
	case s.OnFail.MaxAttempts > 0 && target.MaxAttempts == 0:
		target.MaxAttempts = s.OnFail.MaxAttempts
	case s.OnFail.MaxAttempts > 0 && target.MaxAttempts > 0 && s.OnFail.MaxAttempts > target.MaxAttempts:
		return fmt.Errorf("%w: task %q on_fail.max_attempts (%d) exceeds target coder %q max_attempts (%d)", ErrInvalidGraph, s.NodeKey, s.OnFail.MaxAttempts, target.NodeKey, target.MaxAttempts)
	case s.OnFail.MaxAttempts == 0 && target.MaxAttempts == 0:
		// Declaring on_fail without repeating max_attempts enables 1 retry by default.
		target.MaxAttempts = 2
	}
	return nil
}

func validateNodeOnFail(s *GraphNodeSpec, specs []GraphNodeSpec, byKey map[string]int, depsByKey map[string][]string) error {
	if s.OnFail == nil {
		return nil
	}
	if s.Role != AgentRoleCode && s.Role != AgentRoleVerifier {
		return fmt.Errorf("%w: task %q role=%q cannot define on_fail", ErrInvalidGraph, s.NodeKey, s.Role)
	}
	targetKey := strings.TrimSpace(s.OnFail.RetryTarget)
	if targetKey == "" {
		return fmt.Errorf("%w: task %q on_fail.retry_target is required", ErrInvalidGraph, s.NodeKey)
	}
	s.OnFail.RetryTarget = targetKey
	targetIdx, ok := byKey[targetKey]
	if !ok {
		return fmt.Errorf("%w: task %q on_fail.retry_target unknown task %q", ErrInvalidGraph, s.NodeKey, targetKey)
	}
	if specs[targetIdx].Role != AgentRoleCoder {
		return fmt.Errorf("%w: task %q on_fail.retry_target %q must have role='coder'", ErrInvalidGraph, s.NodeKey, targetKey)
	}
	if !DependsTransitively(depsByKey, s.NodeKey, targetKey) {
		return fmt.Errorf("%w: task %q on_fail.retry_target %q must be a depends_on ancestor", ErrInvalidGraph, s.NodeKey, targetKey)
	}
	if err := promoteOnFailAttempts(s, &specs[targetIdx]); err != nil {
		return err
	}
	if s.Role == AgentRoleVerifier {
		if len(bytes.TrimSpace(s.OutputSchema)) == 0 {
			s.OutputSchema = DefaultVerifierVerdictSchema()
		} else if err := ValidateVerifierPassedSchema(s.OutputSchema); err != nil {
			return err
		}
	}
	return nil
}

// CheckMutatorSerialization rejects parallel mutating nodes (coder or read_only=false code)
// that share the same effective workspace (parent workspace or same workspace_from worktree).
func CheckMutatorSerialization(specs []GraphNodeSpec) error {
	var mutators []GraphNodeSpec
	depsByKey := make(map[string][]string, len(specs))
	for _, s := range specs {
		depsByKey[s.NodeKey] = s.DependsOn
		if s.Role == AgentRoleCoder || (s.Role == AgentRoleCode && !s.IsReadOnlyCode()) {
			mutators = append(mutators, s)
		}
	}
	if len(mutators) <= 1 {
		return nil
	}
	for i := range mutators {
		for j := i + 1; j < len(mutators); j++ {
			a, b := mutators[i], mutators[j]
			if mutatorsUseDistinctWorktrees(a, b) {
				continue
			}
			if !DependsTransitively(depsByKey, a.NodeKey, b.NodeKey) && !DependsTransitively(depsByKey, b.NodeKey, a.NodeKey) {
				return fmt.Errorf("%w: parallel mutating tasks (%q, %q) require depends_on ordering unless isolated in distinct worktrees", ErrInvalidGraph, a.NodeKey, b.NodeKey)
			}
		}
	}
	return nil
}

func mutatorsUseDistinctWorktrees(a, b GraphNodeSpec) bool {
	if a.WorkspaceMode == "worktree" && b.WorkspaceMode == "worktree" {
		return true
	}
	if a.WorkspaceFrom != "" && b.WorkspaceFrom != "" && a.WorkspaceFrom != b.WorkspaceFrom {
		return true
	}
	if a.WorkspaceMode == "worktree" && b.WorkspaceFrom != "" && b.WorkspaceFrom != a.NodeKey {
		return true
	}
	if b.WorkspaceMode == "worktree" && a.WorkspaceFrom != "" && a.WorkspaceFrom != b.NodeKey {
		return true
	}
	return false
}

// DependsTransitively reports whether target depends directly or indirectly on ancestor.
func DependsTransitively(depsByKey map[string][]string, target, ancestor string) bool {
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

// ParseAndValidateAutomationGraphSpec decodes, normalizes, and validates a headless
// automation graph JSON array, returning normalized specs and canonical compact JSON.
func ParseAndValidateAutomationGraphSpec(raw string) ([]GraphNodeSpec, string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return nil, "", nil
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var specs []GraphNodeSpec
	if err := dec.Decode(&specs); err != nil {
		return nil, "", fmt.Errorf("%w: invalid graph_spec JSON: %w", ErrInvalidGraph, err)
	}
	if len(specs) == 0 {
		return nil, "", fmt.Errorf("%w: graph_spec requires at least one node", ErrInvalidGraph)
	}
	if len(specs) > MaxGraphNodes {
		return nil, "", fmt.Errorf("%w: graph_spec allows at most %d nodes (got %d)", ErrInvalidGraph, MaxGraphNodes, len(specs))
	}
	for i := range specs {
		if err := normalizeAutomationGraphNode(i, &specs[i]); err != nil {
			return nil, "", err
		}
	}
	if _, err := ValidateGraphSpecs(specs); err != nil {
		return nil, "", err
	}
	canonical, err := json.Marshal(specs)
	if err != nil {
		return nil, "", fmt.Errorf("%w: marshal canonical graph_spec: %w", ErrInvalidGraph, err)
	}
	return specs, string(canonical), nil
}

func normalizeAutomationGraphNode(i int, s *GraphNodeSpec) error {
	s.NodeKey = strings.TrimSpace(s.NodeKey)
	s.Goal = strings.TrimSpace(s.Goal)
	s.Context = strings.TrimSpace(s.Context)
	s.Command = strings.TrimSpace(s.Command)
	s.WorkspaceMode = strings.TrimSpace(s.WorkspaceMode)
	s.WorkspaceFrom = strings.TrimSpace(s.WorkspaceFrom)
	if s.Role == "" {
		s.Role = AgentRoleResearch
	}
	if s.Goal == "" || utf8.RuneCountInString(s.Goal) > MaxGraphGoalChars {
		return fmt.Errorf("%w: node[%d] (%q) requires goal (1..%d chars)", ErrInvalidGraph, i, s.NodeKey, MaxGraphGoalChars)
	}
	if utf8.RuneCountInString(s.Context) > MaxGraphContextChars {
		return fmt.Errorf("%w: node[%d] (%q) context exceeds %d chars", ErrInvalidGraph, i, s.NodeKey, MaxGraphContextChars)
	}
	if s.Fork {
		return fmt.Errorf("%w: node %q: fork is not supported in headless automation graphs", ErrInvalidGraph, s.NodeKey)
	}
	return nil
}
