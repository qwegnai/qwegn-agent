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

const (
	defaultServerProbeTimeout  = 1800 * time.Millisecond
	defaultStdioStartupTimeout = 45 * time.Second
	stdioSyncWaitTimeout       = 1500 * time.Millisecond
	stdioOfflineRetryBackoff   = 45 * time.Second
)

type managedServer struct {
	name      string
	origin    string
	transport string
	client    *Client
	allowlist []string
	builtin   bool

	mu          sync.Mutex
	probeCancel context.CancelFunc
	probing     bool
	probeDone   chan struct{}
	lastFailure time.Time
	status      config.MCPServerStatus
	cachedDefs  []ToolSchema
}

// CatalogTool describes one discovered tool from a connected MCP server for deferred search.
type CatalogTool struct {
	ServerName  string          `json:"server_name"`
	ToolName    string          `json:"tool_name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
	Origin      string          `json:"origin,omitempty"`
	Status      string          `json:"status"`
}

// Registry manages the built-in Qwegn MCP client plus optional external MCP servers,
// tracking live per-server availability for the sidebar indicator and routing tool calls.
type Registry struct {
	mu       sync.RWMutex
	qwegn    *managedServer
	servers  []*managedServer
	byName   map[string]*managedServer
	resolver SecretResolver
	redactor OutputRedactor
}

// SetSecretSecurity wires a Vault SecretResolver and OutputRedactor onto external MCP servers.
// Call Reload or invoke before building externals so newly created transports inherit them.
func (r *Registry) SetSecretSecurity(resolver SecretResolver, redactor OutputRedactor) {
	r.mu.Lock()
	r.resolver = resolver
	r.redactor = redactor
	for _, s := range r.servers {
		if s.builtin || s.client == nil {
			continue
		}
		s.client.redactor = redactor
		switch tr := s.client.transport.(type) {
		case *StdioTransport:
			tr.mu.Lock()
			tr.serverName = s.name
			tr.resolver = resolver
			tr.redactor = redactor
			tr.mu.Unlock()
		case *HTTPTransport:
			tr.serverName = s.name
			tr.resolver = resolver
			tr.redactor = redactor
		}
	}
	r.mu.Unlock()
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

	servers, byName := buildServerList(qwegnEntry, externals, nil, nil)
	return &Registry{
		qwegn:   qwegnEntry,
		servers: servers,
		byName:  byName,
	}, nil
}

func buildServerList(qwegnEntry *managedServer, externals []config.ExternalMCPServerConfig, resolver SecretResolver, redactor OutputRedactor) ([]*managedServer, map[string]*managedServer) {
	servers := []*managedServer{qwegnEntry}
	byName := map[string]*managedServer{"qwegn": qwegnEntry}

	for _, ext := range externals {
		if !ext.IsEnabled() {
			continue
		}
		srv, err := buildExternalManagedServer(ext, resolver, redactor)
		if err != nil {
			servers = append(servers, &managedServer{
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
		servers = append(servers, srv)
		byName[strings.ToLower(srv.name)] = srv
	}
	return servers, byName
}

func (r *Registry) snapshotServers() []*managedServer {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clone(r.servers)
}

func (r *Registry) lookupServer(name string) (*managedServer, bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	r.mu.RLock()
	defer r.mu.RUnlock()
	srv, ok := r.byName[key]
	return srv, ok
}

func buildExternalManagedServer(ext config.ExternalMCPServerConfig, resolver SecretResolver, redactor OutputRedactor) (*managedServer, error) {
	var tr Transport
	var err error
	switch ext.Transport {
	case "http":
		tr, err = newExternalHTTPTransport(ext.URL, ext.Name, ext.Headers, resolver, redactor)
	case "stdio":
		tr, err = NewStdioTransport(ext.Command, ext.Args, ext.Env, WithStdioSecurity(ext.Name, resolver, redactor))
	default:
		return nil, fmt.Errorf("unsupported transport %q", ext.Transport)
	}
	if err != nil {
		return nil, err
	}
	c := &Client{
		transport: tr,
		allowlist: slices.Clone(ext.Allowlist),
		redactor:  redactor,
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

func newExternalHTTPTransport(endpointURL, serverName string, headers map[string]string, resolver SecretResolver, redactor OutputRedactor) (*HTTPTransport, error) {
	u, err := url.Parse(strings.TrimSpace(endpointURL))
	if err != nil {
		return nil, err
	}
	if strings.ToLower(u.Scheme) == "http" {
		return NewHTTPTransport(endpointURL, "", WithHeaders(headers), WithHTTPSecurity(serverName, resolver, redactor))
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
	t := &HTTPTransport{
		endpointURL: u.String(),
		httpClient:  &http.Client{Timeout: defaultMCPTimeout, Transport: transport},
	}
	_ = WithHeaders(headers)(t)
	_ = WithHTTPSecurity(serverName, resolver, redactor)(t)
	return t, nil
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
	srv, ok := r.lookupServer(serverName)
	if !ok || srv.client == nil {
		return CallResult{}, fmt.Errorf("mcp: server %q is unavailable", serverName)
	}
	if srv.builtin {
		return srv.client.CallAnyTool(ctx, sessionID, requestID, toolName, args)
	}
	if len(srv.allowlist) > 0 && !slices.Contains(srv.allowlist, toolName) {
		return CallResult{}, fmt.Errorf("%w: %s/%s", ErrToolNotAllowed, srv.name, toolName)
	}
	if srv.transport == "stdio" {
		srv.mu.Lock()
		done := srv.probeDone
		probing := srv.probing
		srv.mu.Unlock()
		if probing && done != nil {
			select {
			case <-done:
			case <-ctx.Done():
				return CallResult{}, ctx.Err()
			}
		}
	}
	return srv.client.CallAnyTool(ctx, sessionID, requestID, toolName, args)
}

// WarmExternalServers starts non-blocking background initialization probes for external stdio servers.
func (r *Registry) WarmExternalServers() {
	for _, srv := range r.snapshotServers() {
		if srv.builtin || srv.transport != "stdio" || srv.client == nil {
			continue
		}
		startStdioProbeAsync(srv, false)
	}
}

// Health implements server.MCPHealthProbe for /v1/agent/health compatibility.
func (r *Registry) Health(ctx context.Context) (bool, []string) {
	return r.qwegn.client.Health(ctx)
}

// ServerStatuses probes all configured MCP servers concurrently and returns their live status snapshot.
func (r *Registry) ServerStatuses(ctx context.Context) []config.MCPServerStatus {
	servers := r.snapshotServers()
	var wg sync.WaitGroup
	out := make([]config.MCPServerStatus, len(servers))
	for i, srv := range servers {
		wg.Add(1)
		go func(idx int, s *managedServer) {
			defer wg.Done()
			out[idx] = probeManagedServer(ctx, s, false)
		}(i, srv)
	}
	wg.Wait()
	return out
}

// Reconnect resets cached state for the named server and re-probes initialization + tools/list.
func (r *Registry) Reconnect(ctx context.Context, name string) (config.MCPServerStatus, error) {
	srv, ok := r.lookupServer(name)
	if !ok {
		return config.MCPServerStatus{}, fmt.Errorf("mcp: unknown server %q", name)
	}
	srv.mu.Lock()
	srv.lastFailure = time.Time{}
	done := srv.probeDone
	probing := srv.probing
	srv.mu.Unlock()
	if probing && done != nil && srv.transport == "stdio" {
		if srv.client != nil {
			srv.client.Reset()
		}
		select {
		case <-done:
		case <-ctx.Done():
		}
	} else if srv.client != nil {
		srv.client.Reset()
	}
	st := probeManagedServer(ctx, srv, true)
	return st, nil
}

// Reload replaces external MCP servers from fresh configuration, closes removed transports,
// resets the built-in qwegn client, and re-probes every server concurrently.
func (r *Registry) Reload(ctx context.Context, externals []config.ExternalMCPServerConfig) []config.MCPServerStatus {
	r.mu.RLock()
	resolver, redactor := r.resolver, r.redactor
	r.mu.RUnlock()
	servers, byName := buildServerList(r.qwegn, externals, resolver, redactor)

	r.mu.Lock()
	var toClose []*managedServer
	for _, s := range r.servers {
		if !s.builtin {
			toClose = append(toClose, s)
		}
	}
	r.servers = servers
	r.byName = byName
	r.mu.Unlock()

	for _, s := range toClose {
		s.cancelAndClose()
	}
	if r.qwegn != nil && r.qwegn.client != nil {
		r.qwegn.client.Reset()
	}
	return r.ServerStatuses(ctx)
}

func (s *managedServer) cancelAndClose() {
	s.mu.Lock()
	cancel := s.probeCancel
	s.probeCancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if s.client != nil {
		_ = s.client.Close()
	}
}

// Close closes every managed MCP transport cleanly.
func (r *Registry) Close() error {
	var firstErr error
	for _, s := range r.snapshotServers() {
		s.mu.Lock()
		cancel := s.probeCancel
		s.probeCancel = nil
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if s.client != nil {
			if err := s.client.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func startStdioProbeAsync(s *managedServer, force bool) (chan struct{}, config.MCPServerStatus, bool) {
	s.mu.Lock()
	if s.client == nil {
		st := copyServerStatus(s.status)
		s.mu.Unlock()
		return nil, st, false
	}
	if !force && s.status.Status == config.MCPStatusConnected && s.client.IsAlive() {
		st := copyServerStatus(s.status)
		s.mu.Unlock()
		return nil, st, false
	}
	if !force && s.status.Status == config.MCPStatusOffline && !s.lastFailure.IsZero() && time.Since(s.lastFailure) < stdioOfflineRetryBackoff {
		st := copyServerStatus(s.status)
		s.mu.Unlock()
		return nil, st, false
	}
	if s.probing {
		done := s.probeDone
		st := copyServerStatus(s.status)
		s.mu.Unlock()
		return done, st, true
	}

	probeCtx, cancel := context.WithTimeout(context.Background(), defaultStdioStartupTimeout)
	done := make(chan struct{})
	s.probing = true
	s.probeDone = done
	s.probeCancel = cancel
	s.status.Status = config.MCPStatusConnecting
	s.status.Note = "starting stdio server..."
	if s.status.Tools == nil {
		s.status.Tools = []config.MCPToolSummary{}
	}
	st := copyServerStatus(s.status)
	s.mu.Unlock()

	go func() {
		defer func() {
			cancel()
			s.mu.Lock()
			s.probing = false
			if s.probeDone == done {
				s.probeDone = nil
				s.probeCancel = nil
			}
			s.mu.Unlock()
			close(done)
		}()
		runProbeDefinitions(probeCtx, s)
	}()
	return done, st, true
}

func waitForStdioProbe(ctx context.Context, s *managedServer, done chan struct{}, force bool) config.MCPServerStatus {
	if force {
		select {
		case <-done:
		case <-ctx.Done():
		}
	} else {
		waitTimer := time.NewTimer(stdioSyncWaitTimeout)
		defer waitTimer.Stop()
		select {
		case <-done:
		case <-ctx.Done():
		case <-waitTimer.C:
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return copyServerStatus(s.status)
}

func probeManagedServer(ctx context.Context, s *managedServer, force bool) config.MCPServerStatus {
	if s.client == nil {
		s.mu.Lock()
		st := copyServerStatus(s.status)
		s.mu.Unlock()
		return st
	}
	if s.transport == "stdio" {
		done, st, waiting := startStdioProbeAsync(s, force)
		if !waiting || done == nil {
			return st
		}
		return waitForStdioProbe(ctx, s, done, force)
	}
	if s.client.IsBusy() {
		s.mu.Lock()
		st := copyServerStatus(s.status)
		s.mu.Unlock()
		if st.Status == config.MCPStatusConnected || st.Status == config.MCPStatusDegraded {
			return st
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, defaultServerProbeTimeout)
	defer cancel()
	return runProbeDefinitions(probeCtx, s)
}

func runProbeDefinitions(probeCtx context.Context, s *managedServer) config.MCPServerStatus {
	start := time.Now()
	defs, err := s.client.AllDefinitions(probeCtx)
	latency := max(time.Since(start).Milliseconds(), int64(0))

	s.mu.Lock()
	defer s.mu.Unlock()

	if err != nil {
		s.status.Status = config.MCPStatusOffline
		s.status.Note = err.Error()
		s.status.LatencyMS = latency
		s.lastFailure = time.Now()
		if s.status.Tools == nil {
			s.status.Tools = []config.MCPToolSummary{}
		}
		return copyServerStatus(s.status)
	}

	summaries := make([]config.MCPToolSummary, 0, len(defs))
	allowedDefs := make([]ToolSchema, 0, len(defs))
	for _, d := range defs {
		if len(s.allowlist) > 0 && !slices.Contains(s.allowlist, d.Name) {
			continue
		}
		allowedDefs = append(allowedDefs, ToolSchema{
			Name:        d.Name,
			Description: strings.TrimSpace(d.Description),
			InputSchema: d.InputSchema,
		})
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
	s.lastFailure = time.Time{}
	s.cachedDefs = allowedDefs
	return copyServerStatus(s.status)
}

// SearchTools discovers MCP tools across registered servers (lazily probing unprobed servers),
// ranking matches across tool name, server name, description, and input schema.
func (r *Registry) SearchTools(ctx context.Context, query, serverFilter string, limit int) []CatalogTool {
	if limit <= 0 {
		limit = 10
	} else {
		limit = min(limit, 25)
	}
	srvFilter := strings.ToLower(strings.TrimSpace(serverFilter))
	r.probeConnectingServers(ctx, srvFilter)

	rawQuery := strings.ToLower(strings.TrimSpace(query))
	tokens := tokenizeCatalogQuery(rawQuery)
	matches := r.rankCatalogTools(srvFilter, rawQuery, tokens)
	if len(matches) > limit {
		matches = matches[:limit]
	}

	out := make([]CatalogTool, len(matches))
	for i, m := range matches {
		out[i] = m.tool
	}
	return out
}

type rankedCatalogTool struct {
	tool  CatalogTool
	score int
}

func (r *Registry) probeConnectingServers(ctx context.Context, srvFilter string) {
	var needProbe []*managedServer
	for _, srv := range r.snapshotServers() {
		if srvFilter != "" && strings.ToLower(srv.name) != srvFilter {
			continue
		}
		srv.mu.Lock()
		connecting := srv.client != nil && srv.status.Status == config.MCPStatusConnecting
		srv.mu.Unlock()
		if connecting {
			needProbe = append(needProbe, srv)
		}
	}
	if len(needProbe) == 0 {
		return
	}
	var wg sync.WaitGroup
	for _, srv := range needProbe {
		wg.Add(1)
		go func(s *managedServer) {
			defer wg.Done()
			_ = probeManagedServer(ctx, s, false)
		}(srv)
	}
	wg.Wait()
}

func (r *Registry) rankCatalogTools(srvFilter, rawQuery string, tokens []string) []rankedCatalogTool {
	var matches []rankedCatalogTool
	for _, srv := range r.snapshotServers() {
		if srvFilter != "" && strings.ToLower(srv.name) != srvFilter {
			continue
		}
		srv.mu.Lock()
		st := string(srv.status.Status)
		defs := slices.Clone(srv.cachedDefs)
		origin := srv.origin
		srv.mu.Unlock()

		for _, d := range defs {
			score := scoreCatalogTool(srv.name, d, rawQuery, tokens)
			if rawQuery != "" && score == 0 {
				continue
			}
			matches = append(matches, rankedCatalogTool{
				tool: CatalogTool{
					ServerName:  srv.name,
					ToolName:    d.Name,
					Description: d.Description,
					InputSchema: d.InputSchema,
					Origin:      origin,
					Status:      st,
				},
				score: score,
			})
		}
	}
	slices.SortFunc(matches, func(a, b rankedCatalogTool) int {
		if a.score != b.score {
			return b.score - a.score
		}
		if a.tool.ServerName != b.tool.ServerName {
			return strings.Compare(a.tool.ServerName, b.tool.ServerName)
		}
		return strings.Compare(a.tool.ToolName, b.tool.ToolName)
	})
	return matches
}

func tokenizeCatalogQuery(q string) []string {
	if q == "" {
		return nil
	}
	fields := strings.FieldsFunc(q, func(r rune) bool {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			return false
		}
		return r != '_' && r != '-' && r != '/'
	})
	seen := make(map[string]struct{}, len(fields))
	tokens := make([]string, 0, len(fields))
	for _, f := range fields {
		if f == "" {
			continue
		}
		if _, ok := seen[f]; !ok {
			seen[f] = struct{}{}
			tokens = append(tokens, f)
		}
	}
	return tokens
}

func scoreCatalogTool(serverName string, d ToolSchema, rawQuery string, tokens []string) int {
	if rawQuery == "" {
		return 1
	}
	srvLow := strings.ToLower(serverName)
	nameLow := strings.ToLower(d.Name)
	fullLow := srvLow + "/" + nameLow
	descLow := strings.ToLower(d.Description)
	schemaLow := strings.ToLower(string(d.InputSchema))

	score := 0
	if nameLow == rawQuery || fullLow == rawQuery {
		score += 100
	} else if strings.Contains(nameLow, rawQuery) || strings.Contains(fullLow, rawQuery) {
		score += 40
	}
	for _, tok := range tokens {
		if strings.Contains(nameLow, tok) {
			score += 20
		}
		if strings.Contains(srvLow, tok) {
			score += 12
		}
		if strings.Contains(descLow, tok) {
			score += 8
		}
		if strings.Contains(schemaLow, tok) {
			score += 4
		}
	}
	return score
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
