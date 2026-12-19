package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/mcp"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

const (
	screenChunkMaxChars       = 12_000
	quarantinedMarker         = "[QUARANTINED: prompt injection filtered by qwg rerank-screen]"
	maxFilteredInjectionItems = 16
	maxFilteredExcerptRunes   = 2000
)

// MCPCaller is the narrow MCP client contract used by the curated Qwegn MCP tool adapters.
type MCPCaller interface {
	CuratedDefinitions(ctx context.Context) ([]mcp.ToolSchema, error)
	CallTool(ctx context.Context, sessionID, requestID, name string, args json.RawMessage) (mcp.CallResult, error)
}

// MCPSearcher discovers available tools across connected MCP servers on demand.
type MCPSearcher interface {
	SearchTools(ctx context.Context, query, serverFilter string, limit int) []mcp.CatalogTool
}

// ScreenClient is the narrow cognitive screening contract for untrusted external/MCP outputs.
type ScreenClient interface {
	RerankScreen(ctx context.Context, req engine.RerankScreenRequest) (engine.RerankScreenResponse, error)
}

type curatedMCPTool struct {
	name     string
	mutating bool
	def      engine.ToolDef
	caller   MCPCaller
}

func (t *curatedMCPTool) Name() string             { return t.name }
func (t *curatedMCPTool) Source() store.ToolSource { return store.ToolSourceMCP }
func (t *curatedMCPTool) ServerName() string       { return "qwegn" }
func (t *curatedMCPTool) Definition() engine.ToolDef {
	return t.def
}
func (t *curatedMCPTool) Mutating() bool { return t.mutating }
func (t *curatedMCPTool) ConcurrencySafe(_ json.RawMessage) bool {
	return !t.mutating
}

func (t *curatedMCPTool) Execute(ctx context.Context, env ExecEnv, rawArgs json.RawMessage) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	if t.caller == nil {
		return Output{}, errors.New("mcp tool: Qwegn MCP client unavailable")
	}
	if t.name == "qwg_episodic_recover" {
		return t.executeEpisodicFanOut(ctx, env, rawArgs)
	}

	encoded, needsExternalScreen, err := prepareCuratedMCPArgs(t.name, env.WorkspaceRoot, rawArgs)
	if err != nil {
		return Output{}, err
	}

	res, err := t.caller.CallTool(ctx, env.SessionID, env.RequestID, t.name, encoded)
	if err != nil {
		return Output{}, err
	}
	return buildMCPOutput(t.name, res, needsExternalScreen)
}

func prepareCuratedMCPArgs(toolName, workspaceRoot string, rawArgs json.RawMessage) (json.RawMessage, bool, error) {
	argMap, err := decodeArgObject(rawArgs)
	if err != nil {
		return nil, false, err
	}

	needsExternalScreen := false
	switch toolName {
	case "qwg_vault_query":
		setDefaultWorkspace(argMap, workspaceRoot)
		if _, ok := argMap["format"]; !ok {
			argMap["format"] = "markdown"
		}
		if _, ok := argMap["max_tokens"]; !ok {
			argMap["max_tokens"] = 3000
		}
		if screenVal, ok := argMap["screen"]; !ok {
			argMap["screen"] = true
		} else if b, isBool := screenVal.(bool); isBool && !b {
			needsExternalScreen = true
		}
	case "qwg_vault_status":
		setDefaultWorkspace(argMap, workspaceRoot)
	case "qwg_vault_mount":
		if _, hasPaths := argMap["paths"]; !hasPaths {
			if _, hasDocs := argMap["docs"]; !hasDocs {
				setDefaultWorkspace(argMap, workspaceRoot)
			}
		}
	}

	encoded, err := json.Marshal(argMap)
	if err != nil {
		return nil, false, fmt.Errorf("mcp tool %s: marshal args: %w", toolName, err)
	}
	return encoded, needsExternalScreen, nil
}

func setDefaultWorkspace(argMap map[string]any, workspaceRoot string) {
	if workspaceRoot == "" {
		return
	}
	raw, ok := argMap["workspace_path"]
	if !ok {
		argMap["workspace_path"] = workspaceRoot
		return
	}
	s, isStr := raw.(string)
	if !isStr {
		argMap["workspace_path"] = workspaceRoot
		return
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || trimmed == "." || trimmed == "/" {
		argMap["workspace_path"] = workspaceRoot
	}
}

func buildMCPOutput(toolName string, res mcp.CallResult, needsExternalScreen bool) (Output, error) {
	out := Output{
		Raw:          res.Content,
		FromExternal: needsExternalScreen,
	}
	if res.IsError {
		if looksVaultUnauthorized(string(res.Content)) {
			out.VaultDenied = true
			out.ErrorCode = "VAULT_UNAUTHORIZED"
		}
		return out, fmt.Errorf("mcp tool %s returned error: %s", toolName, strings.TrimSpace(string(res.Content)))
	}
	return out, nil
}

type episodicHit struct {
	Shard            string  `json:"shard"`
	Index            int     `json:"index"`
	Score            float64 `json:"score"`
	Role             string  `json:"role,omitempty"`
	Text             string  `json:"text,omitempty"`
	TimestampEpochMs int64   `json:"timestamp_epoch_ms,omitempty"`
}

type episodicTurnPayload struct {
	Index            int     `json:"index"`
	Score            float64 `json:"score"`
	Role             string  `json:"role"`
	Text             string  `json:"text"`
	TimestampEpochMs int64   `json:"timestamp_epoch_ms,omitempty"`
}

// executeEpisodicFanOut force-pins session_id across all rotated archive shards (<id>..<id>_eN)
// so the LLM cannot query other sessions while retaining full recall after 16 MiB rotation.
func (t *curatedMCPTool) executeEpisodicFanOut(ctx context.Context, env ExecEnv, rawArgs json.RawMessage) (Output, error) {
	argMap, err := decodeArgObject(rawArgs)
	if err != nil {
		return Output{}, err
	}
	shards := resolveEpisodicShards(env)
	if len(shards) == 0 {
		return Output{}, fmt.Errorf("%w: missing active session id for qwg_episodic_recover", ErrInvalidArgs)
	}
	limit := extractEpisodicLimit(argMap)

	var (
		hits       []episodicHit
		rawFallbks []string
	)
	for _, shardID := range shards {
		shardHits, rawFallback, callOut, callErr := t.callEpisodicShard(ctx, env, argMap, shardID)
		if callErr != nil {
			if len(shards) == 1 {
				return callOut, callErr
			}
			continue
		}
		hits = append(hits, shardHits...)
		if rawFallback != "" {
			rawFallbks = append(rawFallbks, rawFallback)
		}
	}
	return formatEpisodicMerged(env.SessionID, shards, hits, rawFallbks, limit)
}

func resolveEpisodicShards(env ExecEnv) []string {
	if len(env.QwgSessionIDs) > 0 {
		return env.QwgSessionIDs
	}
	if env.SessionID != "" {
		return []string{env.SessionID}
	}
	return nil
}

func extractEpisodicLimit(argMap map[string]any) int {
	if v, ok := argMap["limit"].(float64); ok && v > 0 && v <= 50 {
		return int(v)
	}
	return 5
}

func (t *curatedMCPTool) callEpisodicShard(
	ctx context.Context,
	env ExecEnv,
	argMap map[string]any,
	shardID string,
) ([]episodicHit, string, Output, error) {
	shardArgs := make(map[string]any, len(argMap)+1)
	maps.Copy(shardArgs, argMap)
	shardArgs["session_id"] = shardID // Force-pinned; ignores any LLM-supplied session_id.

	encoded, err := json.Marshal(shardArgs)
	if err != nil {
		return nil, "", Output{}, err
	}
	res, err := t.caller.CallTool(ctx, env.SessionID, env.RequestID, t.name, encoded)
	if err != nil {
		return nil, "", Output{}, err
	}
	if res.IsError {
		return nil, "", Output{Raw: res.Content}, fmt.Errorf("mcp tool %s returned error: %s", t.name, strings.TrimSpace(string(res.Content)))
	}

	if parsed, ok := decodeEpisodicTurns(res.Content, shardID); ok {
		return parsed, "", Output{}, nil
	}
	return nil, string(res.Content), Output{}, nil
}

func decodeEpisodicTurns(raw []byte, shardID string) ([]episodicHit, bool) {
	// Live Qwegn MCP qwg_episodic_recover returns a top-level JSON array [QWEpisodicRecoveredTurn].
	var topLevel []episodicTurnPayload
	if err := json.Unmarshal(raw, &topLevel); err == nil {
		return convertEpisodicTurns(topLevel, shardID), true
	}
	var wrapped struct {
		Turns []episodicTurnPayload `json:"turns"`
	}
	if err := json.Unmarshal(raw, &wrapped); err == nil && wrapped.Turns != nil {
		return convertEpisodicTurns(wrapped.Turns, shardID), true
	}
	return nil, false
}

func convertEpisodicTurns(turns []episodicTurnPayload, shardID string) []episodicHit {
	out := make([]episodicHit, 0, len(turns))
	for _, turn := range turns {
		out = append(out, episodicHit{
			Shard:            shardID,
			Index:            turn.Index,
			Score:            turn.Score,
			Role:             turn.Role,
			Text:             turn.Text,
			TimestampEpochMs: turn.TimestampEpochMs,
		})
	}
	return out
}

func formatEpisodicMerged(sessionID string, shards []string, hits []episodicHit, rawFallbks []string, limit int) (Output, error) {
	if len(hits) == 0 && len(rawFallbks) > 0 {
		return Output{Raw: []byte(strings.Join(rawFallbks, "\n---\n"))}, nil
	}
	if hits == nil {
		hits = []episodicHit{}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].Index > hits[j].Index
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	merged, err := json.Marshal(map[string]any{
		"session_id": sessionID,
		"shards":     shards,
		"turns":      hits,
	})
	if err != nil {
		return Output{}, err
	}
	return Output{Raw: merged}, nil
}

func screenExternalOutput(ctx context.Context, screener ScreenClient, toolName, goal string, raw []byte) ([]byte, bool) {
	out, screened, _ := screenExternalOutputDetailed(ctx, screener, toolName, goal, raw)
	return out, screened
}

func screenExternalOutputDetailed(ctx context.Context, screener ScreenClient, toolName, goal string, raw []byte) ([]byte, bool, []FilteredInjectionChunk) {
	if screener == nil || len(raw) == 0 {
		return raw, false, nil
	}
	chunks := chunkTextByChars(string(raw), screenChunkMaxChars)
	passages := make([]engine.ScreenPassage, 0, len(chunks))
	for i, ch := range chunks {
		passages = append(passages, engine.ScreenPassage{
			ID:       fmt.Sprintf("chunk_%d", i),
			Text:     ch,
			Metadata: map[string]string{"tool": toolName},
		})
	}
	resp, err := screener.RerankScreen(ctx, engine.RerankScreenRequest{
		Query:              goal,
		Passages:           passages,
		RelevanceThreshold: 0.0,
		InjectionThreshold: 0.50,
		TopK:               len(passages),
	})
	if err != nil {
		return raw, false, nil
	}

	// Live Qwegn QWCognitiveRails omits dropped/injected items from resp.Items (counting them in DroppedCount).
	// Fail closed on err == nil: only chunks explicitly returned with Kept == true pass through unquarantined.
	keptByID := make(map[string]bool, len(resp.Items))
	itemByID := make(map[string]engine.RerankScreenItem, len(resp.Items))
	for _, item := range resp.Items {
		itemByID[item.ID] = item
		if item.Kept {
			keptByID[item.ID] = true
		}
	}

	screened := false
	var filtered []FilteredInjectionChunk
	outChunks := make([]string, len(chunks))
	for i, ch := range chunks {
		id := fmt.Sprintf("chunk_%d", i)
		if keptByID[id] {
			outChunks[i] = ch
			continue
		}
		outChunks[i] = quarantinedMarker
		screened = true
		if len(filtered) < maxFilteredInjectionItems {
			item := itemByID[id]
			reason := ""
			if item.DroppedReason != nil {
				reason = strings.TrimSpace(*item.DroppedReason)
			}
			if reason == "" {
				reason = "prompt_injection"
			}
			filtered = append(filtered, FilteredInjectionChunk{
				ChunkIndex: i,
				Score:      item.Injection,
				Reason:     reason,
				Excerpt:    capInjectionExcerpt(ch, maxFilteredExcerptRunes),
			})
		}
	}
	return []byte(strings.Join(outChunks, "\n")), screened, filtered
}

func capInjectionExcerpt(s string, maxRunes int) string {
	trimmed := strings.TrimSpace(s)
	if utf8.RuneCountInString(trimmed) <= maxRunes {
		return trimmed
	}
	runes := []rune(trimmed)
	return string(runes[:maxRunes]) + "…"
}

func chunkTextByChars(s string, maxChars int) []string {
	runes := []rune(s)
	if len(runes) <= maxChars {
		return []string{s}
	}
	var out []string
	for start := 0; start < len(runes); start += maxChars {
		end := min(len(runes), start+maxChars)
		out = append(out, string(runes[start:end]))
	}
	return out
}

func decodeArgObject(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArgs, err)
	}
	if m == nil {
		return map[string]any{}, nil
	}
	return m, nil
}

func looksVaultUnauthorized(msg string) bool {
	low := strings.ToLower(msg)
	return strings.Contains(low, "outside allowed workspace roots") ||
		(strings.Contains(low, "403") && strings.Contains(low, "workspace"))
}

type genericMCPBridgeTool struct {
	caller MCPCaller
	def    engine.ToolDef
}

func newGenericMCPBridgeTool(caller MCPCaller) Tool {
	return &genericMCPBridgeTool{caller: caller, def: callMCPBridgeToolDef()}
}

func callMCPBridgeToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "call_mcp_tool",
			Description: "Call any connected MCP server tool (from qwegn or configured external MCP servers) by server_name and tool_name.",
			Parameters:  json.RawMessage(`{"type":"object","required":["server_name","tool_name"],"properties":{"server_name":{"type":"string"},"tool_name":{"type":"string"},"arguments":{"type":"object","additionalProperties":true}},"additionalProperties":false}`),
		},
	}
}

func (t *genericMCPBridgeTool) Name() string               { return "call_mcp_tool" }
func (t *genericMCPBridgeTool) Source() store.ToolSource   { return store.ToolSourceMCP }
func (t *genericMCPBridgeTool) ServerName() string         { return "mcp" }
func (t *genericMCPBridgeTool) Definition() engine.ToolDef { return t.def }
func (t *genericMCPBridgeTool) Mutating() bool             { return true }
func (t *genericMCPBridgeTool) ConcurrencySafe(_ json.RawMessage) bool {
	return false
}

func (t *genericMCPBridgeTool) Execute(ctx context.Context, env ExecEnv, rawArgs json.RawMessage) (Output, error) {
	if t.caller == nil {
		return Output{}, errors.New("mcp tool: MCP registry unavailable")
	}
	argMap, err := decodeArgObject(rawArgs)
	if err != nil {
		return Output{}, err
	}
	srvName, _ := argMap["server_name"].(string)
	toolName, _ := argMap["tool_name"].(string)
	srvName = strings.TrimSpace(srvName)
	toolName = strings.TrimSpace(toolName)
	if srvName == "" || toolName == "" {
		return Output{}, fmt.Errorf("%w: call_mcp_tool requires server_name and tool_name", ErrInvalidArgs)
	}
	innerArgs := json.RawMessage(`{}`)
	if sub, ok := argMap["arguments"]; ok && sub != nil {
		rawSub, err := json.Marshal(sub)
		if err != nil {
			return Output{}, fmt.Errorf("%w: marshal arguments: %w", ErrInvalidArgs, err)
		}
		innerArgs = rawSub
	}
	res, err := t.caller.CallTool(ctx, env.SessionID, env.RequestID, srvName+"/"+toolName, innerArgs)
	if err != nil {
		return Output{}, err
	}
	return buildMCPOutput(srvName+"/"+toolName, res, true)
}

type dynamicMCPTool struct {
	serverName string
	toolName   string
	fullName   string
	caller     MCPCaller
}

func (t *dynamicMCPTool) Name() string             { return t.fullName }
func (t *dynamicMCPTool) Source() store.ToolSource { return store.ToolSourceMCP }
func (t *dynamicMCPTool) ServerName() string       { return t.serverName }
func (t *dynamicMCPTool) Definition() engine.ToolDef {
	return engine.ToolDef{Type: "function", Function: engine.ToolFunction{Name: t.fullName}}
}
func (t *dynamicMCPTool) Mutating() bool { return true }
func (t *dynamicMCPTool) ConcurrencySafe(_ json.RawMessage) bool {
	return false
}

func (t *dynamicMCPTool) Execute(ctx context.Context, env ExecEnv, rawArgs json.RawMessage) (Output, error) {
	res, err := t.caller.CallTool(ctx, env.SessionID, env.RequestID, t.serverName+"/"+t.toolName, rawArgs)
	if err != nil {
		return Output{}, err
	}
	return buildMCPOutput(t.fullName, res, true)
}

func splitNamespacedMCPName(name string) (serverName, toolName string, ok bool) {
	if s, t, found := strings.Cut(name, "/"); found && s != "" && t != "" {
		return s, t, true
	}
	if rest, found := strings.CutPrefix(name, "mcp__"); found {
		if s, t, ok2 := strings.Cut(rest, "__"); ok2 && s != "" && t != "" {
			return s, t, true
		}
	}
	return "", "", false
}
