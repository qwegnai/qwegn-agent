package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/mcp"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

const (
	screenChunkMaxChars = 12_000
	quarantinedMarker   = "[QUARANTINED: prompt injection filtered by qwg rerank-screen]"
)

// MCPCaller is the narrow MCP client contract used by the curated Qwegn MCP tool adapters.
type MCPCaller interface {
	CuratedDefinitions(ctx context.Context) ([]mcp.ToolSchema, error)
	CallTool(ctx context.Context, sessionID, requestID, name string, args json.RawMessage) (mcp.CallResult, error)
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
	if _, ok := argMap["workspace_path"]; !ok && workspaceRoot != "" {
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
	if screener == nil || len(raw) == 0 {
		return raw, false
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
		return raw, false
	}

	// Live Qwegn QWCognitiveRails omits dropped/injected items from resp.Items (counting them in DroppedCount).
	// Fail closed on err == nil: only chunks explicitly returned with Kept == true pass through unquarantined.
	keptByID := make(map[string]bool, len(resp.Items))
	for _, item := range resp.Items {
		if item.Kept {
			keptByID[item.ID] = true
		}
	}

	screened := false
	outChunks := make([]string, len(chunks))
	for i, ch := range chunks {
		id := fmt.Sprintf("chunk_%d", i)
		if keptByID[id] {
			outChunks[i] = ch
		} else {
			outChunks[i] = quarantinedMarker
			screened = true
		}
	}
	return []byte(strings.Join(outChunks, "\n")), screened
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
