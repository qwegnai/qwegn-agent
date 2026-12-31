package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

// Tool is implemented by each built-in Go tool and each curated Qwegn MCP adapter.
type Tool interface {
	Name() string
	Source() store.ToolSource
	ServerName() string
	Definition() engine.ToolDef
	Mutating() bool
	ConcurrencySafe(args json.RawMessage) bool
	Execute(ctx context.Context, env ExecEnv, args json.RawMessage) (Output, error)
}

// RegistryDeps holds concrete/mock dependencies for constructing a frozen 8-tool Registry.
type RegistryDeps struct {
	Runner          sandbox.Runner
	Blobs           BlobStore
	Plans           PlanStore
	MCP             MCPCaller
	MCPSearch       MCPSearcher
	Screener        ScreenClient
	Skills          *config.SkillCatalog
	WebHTTPClient   *http.Client
	Vault           SecretVault
	VaultHTTPClient *http.Client
}

// Registry owns the 8 deterministic v1.0 tools plus on-demand MCP catalog invocation.
type Registry struct {
	order     []string
	byName    map[string]Tool
	frozen    []engine.ToolDef
	blobs     BlobStore
	screener  ScreenClient
	mcp       MCPCaller
	mcpSearch MCPSearcher
}

type builtinTool struct {
	name            string
	mutating        bool
	concurrencySafe bool
	def             engine.ToolDef
	fn              func(ctx context.Context, env ExecEnv, args json.RawMessage) (Output, error)
}

func (b *builtinTool) Name() string               { return b.name }
func (b *builtinTool) Source() store.ToolSource   { return store.ToolSourceBuiltin }
func (b *builtinTool) ServerName() string         { return "builtin" }
func (b *builtinTool) Definition() engine.ToolDef { return b.def }
func (b *builtinTool) Mutating() bool             { return b.mutating }
func (b *builtinTool) ConcurrencySafe(_ json.RawMessage) bool {
	return b.concurrencySafe
}

func (b *builtinTool) Execute(ctx context.Context, env ExecEnv, args json.RawMessage) (Output, error) {
	return b.fn(ctx, env, args)
}

// NewRegistry builds the deterministic v1.0 8-tool Registry (0% Radix KV drift).
func NewRegistry(deps RegistryDeps) (*Registry, error) {
	list := []Tool{
		&builtinTool{
			name:            "read_file",
			mutating:        false,
			concurrencySafe: true,
			def:             readFileToolDef(),
			fn: func(ctx context.Context, env ExecEnv, args json.RawMessage) (Output, error) {
				return executeReadFile(ctx, env, deps.Blobs, args)
			},
		},
		&builtinTool{
			name:            "search_files",
			mutating:        false,
			concurrencySafe: true,
			def:             searchFilesToolDef(),
			fn:              executeSearchFiles,
		},
		&builtinTool{
			name:     "edit_file",
			mutating: true,
			def:      editFileToolDef(),
			fn: func(ctx context.Context, env ExecEnv, args json.RawMessage) (Output, error) {
				return executeEditFile(ctx, env, deps.Blobs, args)
			},
		},
		&builtinTool{
			name:     "run_shell",
			mutating: true,
			def:      runShellToolDef(),
			fn: func(ctx context.Context, env ExecEnv, args json.RawMessage) (Output, error) {
				return executeRunShell(ctx, deps.Runner, env, args)
			},
		},
		&curatedMCPTool{
			name:     "qwg_vault_query",
			mutating: false,
			def:      vaultQueryToolDef(),
			caller:   deps.MCP,
		},
		&curatedMCPTool{
			name:     "qwg_vault_status",
			mutating: false,
			def:      vaultStatusToolDef(),
			caller:   deps.MCP,
		},
		&curatedMCPTool{
			name:     "qwg_vault_mount",
			mutating: true,
			def:      vaultMountToolDef(),
			caller:   deps.MCP,
		},
		&curatedMCPTool{
			name:     "qwg_episodic_recover",
			mutating: false,
			def:      episodicRecoverToolDef(),
			caller:   deps.MCP,
		},
	}

	searcher := deps.MCPSearch
	if searcher == nil {
		if ms, ok := deps.MCP.(MCPSearcher); ok {
			searcher = ms
		}
	}

	r := &Registry{
		order:     make([]string, 0, len(list)),
		byName:    make(map[string]Tool, len(list)+8),
		frozen:    make([]engine.ToolDef, 0, len(list)),
		blobs:     deps.Blobs,
		screener:  deps.Screener,
		mcp:       deps.MCP,
		mcpSearch: searcher,
	}
	for _, t := range list {
		r.order = append(r.order, t.Name())
		r.byName[t.Name()] = t
		r.frozen = append(r.frozen, t.Definition())
	}
	r.byName["call_mcp_tool"] = newGenericMCPBridgeTool(deps.MCP)
	r.byName["load_skill"] = newLoadSkillTool(deps.Skills)
	r.byName["update_plan"] = newUpdatePlanTool(deps.Plans)
	r.byName["ask_user"] = newAskUserTool()
	r.byName["search_mcp_tools"] = newSearchMCPTool(searcher)
	r.byName["delegate_task"] = newDelegateTaskTool()
	r.byName["manage_process"] = newManageProcessTool()
	r.byName[ManageAutomationToolName] = newManageAutomationTool()
	r.byName[ManageMCPServersToolName] = newManageMCPServersTool()
	r.byName[ManageSkillsToolName] = newManageSkillsTool(deps.Skills)
	for _, wt := range buildWebTools(newWebRuntime(deps.WebHTTPClient)) {
		r.byName[wt.Name()] = wt
	}
	for _, vt := range buildVaultTools(deps.Vault, deps.Runner, deps.VaultHTTPClient) {
		r.byName[vt.Name()] = vt
	}
	return r, nil
}

func buildWebTools(rt *webRuntime) []Tool {
	return []Tool{
		&builtinTool{
			name:            "web_search",
			mutating:        false,
			concurrencySafe: true,
			def:             webSearchToolDef(),
			fn: func(ctx context.Context, env ExecEnv, args json.RawMessage) (Output, error) {
				return executeWebSearch(ctx, env, rt, args)
			},
		},
		&builtinTool{
			name:            "web_fetch",
			mutating:        false,
			concurrencySafe: true,
			def:             webFetchToolDef(),
			fn: func(ctx context.Context, env ExecEnv, args json.RawMessage) (Output, error) {
				return executeWebFetch(ctx, env, rt, args)
			},
		},
		&builtinTool{
			name:     "download_file",
			mutating: true,
			def:      downloadFileToolDef(),
			fn: func(ctx context.Context, env ExecEnv, args json.RawMessage) (Output, error) {
				return executeDownloadFile(ctx, env, rt, args)
			},
		},
	}
}

// WebToolDefs returns the canonical Tier-2 web and download tool definitions appended when web_tools_enabled is true.
func WebToolDefs() []engine.ToolDef {
	return []engine.ToolDef{
		webSearchToolDef(),
		webFetchToolDef(),
		downloadFileToolDef(),
	}
}

// UpdatePlanToolDef returns the structured planning tool definition without ask_user.
func UpdatePlanToolDef() engine.ToolDef {
	return updatePlanToolDef()
}

// PlanningToolDefs returns the structured planning and human-in-the-loop tool definitions
// appended deterministically after the frozen 8-tool prefix.
func PlanningToolDefs() []engine.ToolDef {
	return []engine.ToolDef{
		updatePlanToolDef(),
		askUserToolDef(),
	}
}

// SearchMCPToolsDef returns the deferred MCP catalog search schema.
func SearchMCPToolsDef() engine.ToolDef {
	return searchMCPToolsDef()
}

// DelegateTaskToolDef returns the subagent/DAG orchestration tool schema.
func DelegateTaskToolDef() engine.ToolDef {
	return delegateTaskToolDef()
}

// ManageProcessToolDef returns the session background process management tool schema.
func ManageProcessToolDef() engine.ToolDef {
	return manageProcessToolDef()
}

// HasMCPSearch reports whether an MCP catalog searcher is wired into the registry.
func (r *Registry) HasMCPSearch() bool {
	return r.mcpSearch != nil
}

// CallMCPToolDef returns the on-demand schema for invoking any connected external or catalog MCP tool.
func CallMCPToolDef() engine.ToolDef {
	return callMCPBridgeToolDef()
}

// FrozenDefinitions returns a fresh copy of the 8 fixed tool schemas in canonical order.
func (r *Registry) FrozenDefinitions() []engine.ToolDef {
	return slices.Clone(r.frozen)
}

// Get returns the named Tool if registered (or an on-demand adapter for <server>/<tool> MCP calls).
func (r *Registry) Get(name string) (Tool, bool) {
	if t, ok := r.byName[name]; ok {
		return t, true
	}
	if serverName, toolName, ok := splitNamespacedMCPName(name); ok && r.mcp != nil {
		return &dynamicMCPTool{
			serverName: serverName,
			toolName:   toolName,
			fullName:   name,
			caller:     r.mcp,
		}, true
	}
	return nil, false
}

// Execute runs the named tool, screens untrusted external outputs, and applies the two-tier output budget.
func (r *Registry) Execute(ctx context.Context, env ExecEnv, name string, args json.RawMessage) (BudgetedOutput, error) {
	out, execErr := r.ExecuteRaw(ctx, env, name, args)
	if errorsIsUnknownTool(execErr) {
		return BudgetedOutput{}, execErr
	}
	raw := out.Raw
	screened := false
	var filteredChunks []FilteredInjectionChunk
	if out.FromExternal && r.screener != nil && len(raw) > 0 {
		raw, screened, filteredChunks = screenExternalOutputDetailed(ctx, r.screener, name, env.UserGoal, raw)
	}
	result, budgetErr := r.budgetToolOutput(ctx, out, raw, screened, filteredChunks)
	if budgetErr != nil {
		return BudgetedOutput{}, budgetErr
	}
	return result, execErr
}

// ExecuteRaw runs the named tool without screening or output budgeting so callers can batch-screen parallel outputs.
func (r *Registry) ExecuteRaw(ctx context.Context, env ExecEnv, name string, args json.RawMessage) (Output, error) {
	tool, ok := r.Get(name)
	if !ok {
		return Output{}, fmt.Errorf("%w: %s", ErrUnknownTool, name)
	}
	return tool.Execute(ctx, env, args)
}

func (r *Registry) budgetToolOutput(
	ctx context.Context,
	out Output,
	raw []byte,
	screened bool,
	filteredChunks []FilteredInjectionChunk,
) (BudgetedOutput, error) {
	inline, excerpt, blobID, truncated, budgetErr := BudgetOutput(ctx, raw, r.blobs)
	if budgetErr != nil {
		return BudgetedOutput{}, budgetErr
	}
	return BudgetedOutput{
		OutputInline:      inline,
		OutputBlobID:      blobID,
		OutputBytes:       int64(len(raw)),
		LLMExcerpt:        excerpt,
		Truncated:         truncated,
		ExitCode:          out.ExitCode,
		ErrorCode:         out.ErrorCode,
		Edit:              out.Edit,
		InjectionScreened: screened,
		FilteredChunks:    filteredChunks,
		VaultDenied:       out.VaultDenied,
	}, nil
}

func readFileToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "read_file",
			Description: "Read UTF-8 text lines from a workspace file or conversation artifact/scratch file (capped at 400 lines / 32 KiB), list a directory (honoring .gitignore; use '.' for workspace root, '@artifacts' or '@scratch' for conversation dirs), or read from a session-owned output blob_id.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string","description":"Workspace-relative path, or '@artifacts/<file>' / '@scratch/<file>' for conversation artifacts and scratchpad"},"blob_id":{"type":"string","description":"64-hex SHA-256 of a session-owned tool output blob"},"offset_line":{"type":"integer","minimum":1},"limit_lines":{"type":"integer","minimum":1,"maximum":400}},"additionalProperties":false}`),
		},
	}
}

func searchFilesToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "search_files",
			Description: "Search file contents (mode='content') or list matching file paths (mode='files') in the workspace or '@artifacts'/'@scratch' using .gitignore rules and optional glob/regex filtering.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"mode":{"type":"string","enum":["content","files"],"description":"'content' (default when pattern is set) searches inside files; 'files' lists matching relative file paths without reading file contents"},"pattern":{"type":"string","description":"Regex or literal pattern (matched against file lines in 'content' mode, or relative paths in 'files' mode)"},"path":{"type":"string","description":"Optional directory or file path relative to workspace, or '@artifacts'/'@scratch'"},"glob":{"type":"string","description":"Filename or relative path glob (supports ** in path globs)"},"literal":{"type":"boolean"},"case_insensitive":{"type":"boolean"},"max_results":{"type":"integer","minimum":1,"maximum":200}},"additionalProperties":false}`),
		},
	}
}

func editFileToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "edit_file",
			Description: "Create, modify (single exact replacement or atomic multi-hunk edits[]), or delete a file with atomic write and hash-checked Undo support. Use '@artifacts/<file>' for plans, reports, diagrams, and deliverables, '@scratch/<file>' for helper scripts/temp files, or workspace-relative paths only when changing repository files.",
			Parameters:  json.RawMessage(`{"type":"object","required":["path"],"properties":{"path":{"type":"string","description":"Target path: '@artifacts/<file>' (persistent conversation deliverables), '@scratch/<file>' (temporary scripts/data), or workspace-relative path for project changes"},"action":{"type":"string","enum":["modify","create","delete"],"description":"Operation: 'modify' (default), 'create' (new file; put full file contents in 'replacement'), or 'delete'"},"target":{"type":"string","description":"Exact text to replace for single-hunk 'modify' (unused for 'create' or when 'edits' is set)"},"replacement":{"type":"string","description":"Replacement text for single-hunk 'modify', or full file content when action is 'create'"},"replace_all":{"type":"boolean"},"edits":{"type":"array","minItems":1,"description":"Atomic multi-hunk replacements against the original file for action='modify'","items":{"type":"object","required":["target"],"properties":{"target":{"type":"string"},"replacement":{"type":"string"},"replace_all":{"type":"boolean"}},"additionalProperties":false}},"expected_sha256":{"type":"string","description":"Optional 64-hex SHA-256 guard against concurrent modification before modify/delete"}},"additionalProperties":false}`),
		},
	}
}

func runShellToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "run_shell",
			Description: "Run a POSIX shell command inside a network-isolated macOS Seatbelt sandbox rooted at the workspace (with '$QWG_ARTIFACTS' and '$QWG_SCRATCH' env vars available for conversation deliverables and scratch files; optionally in background for daemons/dev servers).",
			Parameters:  json.RawMessage(`{"type":"object","required":["command"],"properties":{"command":{"type":"string"},"cwd":{"type":"string","description":"Optional working directory: workspace-relative/absolute path, '@artifacts', or '@scratch'. Pass the worktree path (e.g. 'out/worktrees/<task>') when working in a linked worktree, '@scratch' for scratchpad scripts, or '.' at workspace root."},"timeout_seconds":{"type":"integer","minimum":1,"maximum":600,"description":"Optional shorter timeout cap in seconds; omit to use the user's configured Tool Timeout setting."},"background":{"type":"boolean","description":"Start as a session-owned background process and return immediately with its process_id"},"label":{"type":"string","description":"Optional short label when background=true (e.g. 'dev-server')"}},"additionalProperties":false}`),
		},
	}
}

func vaultQueryToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "qwg_vault_query",
			Description: "Query Qwegn Cognitive Vault v2 for indexed codebase declarations, symbols, and specs.",
			Parameters:  json.RawMessage(`{"type":"object","required":["query"],"properties":{"query":{"type":"string"},"workspace_path":{"type":"string"},"max_tokens":{"type":"integer"},"screen":{"type":"boolean"},"format":{"type":"string"}},"additionalProperties":true}`),
		},
	}
}

func vaultStatusToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "qwg_vault_status",
			Description: "Inspect Qwegn Cognitive Vault v2 index status for the active workspace.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"workspace_path":{"type":"string"}},"additionalProperties":true}`),
		},
	}
}

func vaultMountToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "qwg_vault_mount",
			Description: "Index or mount a workspace into Qwegn Cognitive Vault v2.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"workspace_path":{"type":"string"}},"additionalProperties":true}`),
		},
	}
}

func episodicRecoverToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "qwg_episodic_recover",
			Description: "Recover verbatim archived turns, SHAs, paths, or error logs from this session's episodic store.",
			Parameters:  json.RawMessage(`{"type":"object","required":["query"],"properties":{"query":{"type":"string"},"limit":{"type":"integer","minimum":1,"maximum":50}},"additionalProperties":true}`),
		},
	}
}

func webSearchToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "web_search",
			Description: "Search the public web via the configured search provider and return screened URLs and snippets.",
			Parameters:  json.RawMessage(`{"type":"object","required":["query"],"properties":{"query":{"type":"string"},"limit":{"type":"integer","minimum":1,"maximum":10},"domain":{"type":"string","description":"Optional hostname filter (e.g. 'go.dev')"},"freshness":{"type":"string","enum":["day","week","month"],"description":"Optional recency filter ('day', 'week', or 'month')"}},"additionalProperties":false}`),
		},
	}
}

func webFetchToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "web_fetch",
			Description: "Fetch a public HTTP/HTTPS text or HTML page (SSRF-hardened), convert HTML to Markdown, and screen for prompt injection.",
			Parameters:  json.RawMessage(`{"type":"object","required":["url"],"properties":{"url":{"type":"string"},"max_chars":{"type":"integer","minimum":1000,"maximum":32000},"raw":{"type":"boolean"}},"additionalProperties":false}`),
		},
	}
}

func downloadFileToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "download_file",
			Description: "Stream a public HTTP/HTTPS resource atomically to a workspace-relative dest_path with SSRF protection, size limits, and optional SHA-256 verification.",
			Parameters:  json.RawMessage(`{"type":"object","required":["url","dest_path"],"properties":{"url":{"type":"string"},"dest_path":{"type":"string","description":"Relative workspace destination path"},"expected_sha256":{"type":"string","description":"Optional 64-hex SHA-256 verification hash"},"max_bytes":{"type":"integer","minimum":1},"overwrite":{"type":"boolean"}},"additionalProperties":false}`),
		},
	}
}
