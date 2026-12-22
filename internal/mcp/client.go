package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

const mcpProtocolVersion = "2025-03-26"

// ErrToolNotAllowed reports a call targeting a tool outside the curated allowlist.
var ErrToolNotAllowed = errors.New("mcp: tool not in curated allowlist")

type statefulTransport interface {
	SessionGeneration() uint64
}

type busyTransport interface {
	IsBusy() bool
}

type aliveTransport interface {
	IsAlive() bool
}

type resettableTransport interface {
	Reset()
}

// Client manages stateless MCP handshake, allowlist-filtered discovery, and tool calls.
type Client struct {
	transport Transport
	allowlist []string
	redactor  OutputRedactor

	initMu      sync.Mutex
	mu          sync.Mutex
	initialized bool
	initGen     uint64
	cachedDefs  []ToolSchema
}

// NewClient constructs an allowlist-enforced MCP client over transport.
func NewClient(transport Transport, allowlist []string) (*Client, error) {
	if transport == nil {
		return nil, errors.New("mcp: transport must not be nil")
	}
	if len(allowlist) == 0 {
		allowlist = CuratedQwegnTools()
	}
	return &Client{
		transport: transport,
		allowlist: slices.Clone(allowlist),
	}, nil
}

// CuratedDefinitions lazily initializes the stateless MCP session and returns the curated tools
// in canonical allowlist order (guaranteeing 0% Radix KV tool-prefix drift).
func (c *Client) CuratedDefinitions(ctx context.Context) ([]ToolSchema, error) {
	c.mu.Lock()
	if c.isInitializedLocked() && len(c.cachedDefs) > 0 {
		out := slices.Clone(c.cachedDefs)
		c.mu.Unlock()
		return out, nil
	}
	c.mu.Unlock()

	curated, _, err := c.fetchDefinitions(ctx)
	return curated, err
}

// AllDefinitions fetches all tool definitions advertised by the MCP server's tools/list.
func (c *Client) AllDefinitions(ctx context.Context) ([]ToolSchema, error) {
	_, all, err := c.fetchDefinitions(ctx)
	return all, err
}

// IsBusy reports whether the underlying transport currently has an in-flight RPC call.
func (c *Client) IsBusy() bool {
	if bt, ok := c.transport.(busyTransport); ok {
		return bt.IsBusy()
	}
	return false
}

// IsAlive reports whether a stateful subprocess transport is still running.
// Stateless transports (such as HTTP) always return true.
func (c *Client) IsAlive() bool {
	if at, ok := c.transport.(aliveTransport); ok {
		return at.IsAlive()
	}
	return true
}

// Reset clears cached initialization state so the next call re-handshakes with the server.
func (c *Client) Reset() {
	c.mu.Lock()
	c.initialized = false
	c.initGen = 0
	c.cachedDefs = nil
	c.mu.Unlock()

	if rt, ok := c.transport.(resettableTransport); ok {
		rt.Reset()
	}
}

func (c *Client) transportGen() uint64 {
	if st, ok := c.transport.(statefulTransport); ok {
		return st.SessionGeneration()
	}
	return 0
}

func (c *Client) isInitializedLocked() bool {
	return c.initialized && c.initGen == c.transportGen()
}

func (c *Client) fetchCuratedDefinitions(ctx context.Context) ([]ToolSchema, error) {
	curated, _, err := c.fetchDefinitions(ctx)
	return curated, err
}

func (c *Client) fetchDefinitions(ctx context.Context) ([]ToolSchema, []ToolSchema, error) {
	if err := c.ensureInitialized(ctx); err != nil {
		return nil, nil, err
	}

	raw, err := c.transport.Call(ctx, "", "", "tools/list", map[string]any{})
	if err != nil {
		return nil, nil, fmt.Errorf("mcp: tools/list: %w", err)
	}

	var listResp struct {
		Tools []ToolSchema `json:"tools"`
	}
	if err := json.Unmarshal(raw, &listResp); err != nil {
		return nil, nil, fmt.Errorf("mcp: decode tools/list: %w", err)
	}

	byName := make(map[string]ToolSchema, len(listResp.Tools))
	for _, tool := range listResp.Tools {
		byName[tool.Name] = tool
	}

	ordered := make([]ToolSchema, 0, len(c.allowlist))
	for _, allowed := range c.allowlist {
		if def, ok := byName[allowed]; ok {
			ordered = append(ordered, def)
		}
	}

	c.mu.Lock()
	c.cachedDefs = ordered
	c.mu.Unlock()
	return slices.Clone(ordered), slices.Clone(listResp.Tools), nil
}

// CallTool invokes one allowlisted (or catalog-opened) MCP tool via tools/call and unwraps its text payload.
func (c *Client) CallTool(ctx context.Context, sessionID, requestID, name string, args json.RawMessage) (CallResult, error) {
	if len(c.allowlist) > 0 && !slices.Contains(c.allowlist, name) {
		return CallResult{}, fmt.Errorf("%w: %s", ErrToolNotAllowed, name)
	}
	return c.callUnfiltered(ctx, sessionID, requestID, name, args)
}

// CallAnyTool invokes a named MCP tool without checking the curated KV-prefix allowlist (used by explicit /mcp calls).
func (c *Client) CallAnyTool(ctx context.Context, sessionID, requestID, name string, args json.RawMessage) (CallResult, error) {
	return c.callUnfiltered(ctx, sessionID, requestID, name, args)
}

func (c *Client) callUnfiltered(ctx context.Context, sessionID, requestID, name string, args json.RawMessage) (CallResult, error) {
	if err := c.ensureInitialized(ctx); err != nil {
		return CallResult{}, err
	}

	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	params := map[string]any{
		"name":      name,
		"arguments": json.RawMessage(args),
	}
	raw, err := c.transport.Call(ctx, sessionID, requestID, "tools/call", params)
	if err != nil {
		return CallResult{}, fmt.Errorf("mcp: tools/call(%s): %s", name, redactStringIfSet(c.redactor, err.Error()))
	}

	var wire struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return CallResult{}, fmt.Errorf("mcp: decode tools/call(%s): %s", name, redactStringIfSet(c.redactor, err.Error()))
	}

	var parts []string
	for _, item := range wire.Content {
		if item.Text != "" {
			parts = append(parts, item.Text)
		}
	}
	content := redactBytesIfSet(c.redactor, []byte(strings.Join(parts, "\n")))
	return CallResult{
		Content: content,
		IsError: wire.IsError,
	}, nil
}

// Health performs a live MCP probe and reports curated tool availability.
func (c *Client) Health(ctx context.Context) (bool, []string) {
	defs, err := c.fetchCuratedDefinitions(ctx)
	if err != nil {
		return false, nil
	}
	names := make([]string, 0, len(defs))
	for _, d := range defs {
		names = append(names, d.Name)
	}
	return len(names) == len(c.allowlist), names
}

// Close releases underlying transport resources.
func (c *Client) Close() error {
	return c.transport.Close()
}

func (c *Client) ensureInitialized(ctx context.Context) error {
	c.mu.Lock()
	already := c.isInitializedLocked()
	c.mu.Unlock()
	if already {
		return nil
	}

	c.initMu.Lock()
	defer c.initMu.Unlock()

	c.mu.Lock()
	already = c.isInitializedLocked()
	c.mu.Unlock()
	if already {
		return nil
	}

	initParams := map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]string{
			"name":    mcpClientIdentityValue,
			"version": "0.1.0",
		},
	}
	if _, err := c.transport.Call(ctx, "", "", "initialize", initParams); err != nil {
		return fmt.Errorf("mcp: initialize: %w", err)
	}
	// Stateless server returns 202 Accepted with empty body for notifications/initialized.
	if _, err := c.transport.Call(ctx, "", "", "notifications/initialized", nil); err != nil {
		return fmt.Errorf("mcp: notifications/initialized: %w", err)
	}

	c.mu.Lock()
	c.initialized = true
	c.initGen = c.transportGen()
	c.mu.Unlock()
	return nil
}
