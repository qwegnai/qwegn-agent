package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

const defaultServerProbeTimeout = 1800 * time.Millisecond

type managedServer struct {
	name      string
	origin    string
	transport string
	client    *Client
	allowlist []string
	builtin   bool

	mu     sync.Mutex
	status config.MCPServerStatus
}

// Registry manages the built-in Qwegn MCP client plus optional external MCP servers,
// tracking live per-server availability for the sidebar indicator and routing tool calls.
type Registry struct {
	qwegn   *managedServer
	servers []*managedServer
	byName  map[string]*managedServer
}

// NewRegistry builds a Registry wrapping the required built-in qwegn *Client and external configs.
func NewRegistry(qwegnClient *Client, externals []config.ExternalMCPServerConfig) (*Registry, error) {
	if qwegnClient == nil {
		return nil, errors.New("mcp: built-in qwegn client must not be nil")
	}
	qwegnEntry := &managedServer{
		name:      "qwegn",
		origin:    "built-in /mcp",
		transport: "http",
		client:    qwegnClient,
		builtin:   true,
		status: config.MCPServerStatus{
			ID:        "qwegn",
			Name:      "qwegn",
			Origin:    "built-in /mcp",
			Transport: "http",
			Status:    config.MCPStatusConnecting,
			Tools:     []config.MCPToolSummary{},
		},
	}

	r := &Registry{
		qwegn:   qwegnEntry,
		servers: []*managedServer{qwegnEntry},
		byName:  map[string]*managedServer{"qwegn": qwegnEntry},
	}

	for _, ext := range externals {
		if !ext.IsEnabled() {
			continue
		}
		srv, err := buildExternalManagedServer(ext)
		if err != nil {
			r.servers = append(r.servers, &managedServer{
				name:      ext.Name,
				origin:    "external " + ext.Transport,
				transport: ext.Transport,
				status: config.MCPServerStatus{
					ID:        ext.Name,
					Name:      ext.Name,
					Origin:    "external " + ext.Transport,
					Transport: ext.Transport,
					Status:    config.MCPStatusOffline,
					Note:      err.Error(),
					Tools:     []config.MCPToolSummary{},
				},
			})
			continue
		}
		r.servers = append(r.servers, srv)
		r.byName[srv.name] = srv
	}
	return r, nil
}

func buildExternalManagedServer(ext config.ExternalMCPServerConfig) (*managedServer, error) {
	var tr Transport
	var err error
	switch ext.Transport {
	case "http":
		tr, err = newExternalHTTPTransport(ext.URL)
	case "stdio":
		tr, err = NewStdioTransport(ext.Command, ext.Args, ext.Env)
	default:
		return nil, fmt.Errorf("unsupported transport %q", ext.Transport)
	}
	if err != nil {
		return nil, err
	}
	c := &Client{
		transport: tr,
		allowlist: slices.Clone(ext.Allowlist),
	}
	return &managedServer{
		name:      ext.Name,
		origin:    "external " + ext.Transport,
		transport: ext.Transport,
		client:    c,
		allowlist: slices.Clone(ext.Allowlist),
		status: config.MCPServerStatus{
			ID:        ext.Name,
			Name:      ext.Name,
			Origin:    "external " + ext.Transport,
			Transport: ext.Transport,
			Status:    config.MCPStatusConnecting,
			Tools:     []config.MCPToolSummary{},
		},
	}, nil
}

func newExternalHTTPTransport(endpointURL string) (*HTTPTransport, error) {
	u, err := url.Parse(strings.TrimSpace(endpointURL))
	if err != nil {
		return nil, err
	}
	if strings.ToLower(u.Scheme) == "http" {
		return NewHTTPTransport(endpointURL, "")
	}
	if strings.ToLower(u.Scheme) != "https" || u.Host == "" {
		return nil, errors.New("external HTTP MCP requires https:// or loopback http://")
	}
	var transport *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = dt.Clone()
	} else {
		transport = &http.Transport{}
	}
	return &HTTPTransport{
		endpointURL: u.String(),
		httpClient:  &http.Client{Timeout: defaultMCPTimeout, Transport: transport},
	}, nil
}

// CuratedDefinitions delegates to the built-in qwegn MCP client so the KV-cached tool prefix stays frozen.
func (r *Registry) CuratedDefinitions(ctx context.Context) ([]ToolSchema, error) {
	return r.qwegn.client.CuratedDefinitions(ctx)
}

// CallTool invokes a built-in qwegn curated tool or a namespaced <server>/<tool> call.
func (r *Registry) CallTool(ctx context.Context, sessionID, requestID, name string, args json.RawMessage) (CallResult, error) {
	if srvName, toolName, ok := splitNamespacedTool(name); ok {
		return r.CallNamedTool(ctx, sessionID, requestID, srvName, toolName, args)
	}
	return r.qwegn.client.CallTool(ctx, sessionID, requestID, name, args)
}

// CallNamedTool dispatches tools/call to serverName/toolName across registered MCP servers.
func (r *Registry) CallNamedTool(ctx context.Context, sessionID, requestID, serverName, toolName string, args json.RawMessage) (CallResult, error) {
	srv, ok := r.byName[strings.ToLower(strings.TrimSpace(serverName))]
	if !ok || srv.client == nil {
		return CallResult{}, fmt.Errorf("mcp: server %q is unavailable", serverName)
	}
	if srv.builtin {
		return srv.client.CallAnyTool(ctx, sessionID, requestID, toolName, args)
	}
	if len(srv.allowlist) > 0 && !slices.Contains(srv.allowlist, toolName) {
		return CallResult{}, fmt.Errorf("%w: %s/%s", ErrToolNotAllowed, srv.name, toolName)
	}
	return srv.client.CallAnyTool(ctx, sessionID, requestID, toolName, args)
}

// Health implements server.MCPHealthProbe for /v1/agent/health compatibility.
func (r *Registry) Health(ctx context.Context) (bool, []string) {
	return r.qwegn.client.Health(ctx)
}

// ServerStatuses probes all configured MCP servers concurrently and returns their live status snapshot.
func (r *Registry) ServerStatuses(ctx context.Context) []config.MCPServerStatus {
	var wg sync.WaitGroup
	out := make([]config.MCPServerStatus, len(r.servers))
	for i, srv := range r.servers {
		wg.Add(1)
		go func(idx int, s *managedServer) {
			defer wg.Done()
			out[idx] = probeManagedServer(ctx, s)
		}(i, srv)
	}
	wg.Wait()
	return out
}

// Reconnect resets cached state for the named server and re-probes initialization + tools/list.
func (r *Registry) Reconnect(ctx context.Context, name string) (config.MCPServerStatus, error) {
	key := strings.ToLower(strings.TrimSpace(name))
	srv, ok := r.byName[key]
	if !ok {
		return config.MCPServerStatus{}, fmt.Errorf("mcp: unknown server %q", name)
	}
	if srv.client != nil {
		srv.client.Reset()
	}
	st := probeManagedServer(ctx, srv)
	return st, nil
}

// Close closes every managed MCP transport cleanly.
func (r *Registry) Close() error {
	var firstErr error
	for _, s := range r.servers {
		if s.client != nil {
			if err := s.client.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func probeManagedServer(ctx context.Context, s *managedServer) config.MCPServerStatus {
	if s.client == nil {
		s.mu.Lock()
		st := s.status
		s.mu.Unlock()
		return st
	}
	probeCtx, cancel := context.WithTimeout(ctx, defaultServerProbeTimeout)
	defer cancel()

	start := time.Now()
	defs, err := s.client.AllDefinitions(probeCtx)
	latency := max(time.Since(start).Milliseconds(), int64(0))

	s.mu.Lock()
	defer s.mu.Unlock()

	if err != nil {
		s.status.Status = config.MCPStatusOffline
		s.status.Note = err.Error()
		s.status.LatencyMS = latency
		if s.status.Tools == nil {
			s.status.Tools = []config.MCPToolSummary{}
		}
		return copyServerStatus(s.status)
	}

	summaries := make([]config.MCPToolSummary, 0, len(defs))
	for _, d := range defs {
		if len(s.allowlist) > 0 && !slices.Contains(s.allowlist, d.Name) {
			continue
		}
		summaries = append(summaries, config.MCPToolSummary{
			Name:        d.Name,
			Description: strings.TrimSpace(d.Description),
			Available:   true,
		})
	}
	s.status.Status = config.MCPStatusConnected
	s.status.Note = ""
	s.status.Tools = summaries
	s.status.TotalTools = len(summaries)
	s.status.LatencyMS = latency
	return copyServerStatus(s.status)
}

func copyServerStatus(st config.MCPServerStatus) config.MCPServerStatus {
	out := st
	out.Tools = slices.Clone(st.Tools)
	return out
}

func splitNamespacedTool(name string) (serverName, toolName string, ok bool) {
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
