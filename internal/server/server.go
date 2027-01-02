package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/automation"
	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/ui"
	"github.com/qwegnai/qwegn-agent/internal/vault"
)

const (
	defaultMaxSSEConns       = 8
	defaultMaxGlobalSSEConns = 8
	defaultReadHeaderTime    = 10 * time.Second
)

// SessionStore is the narrow persistence contract required by HTTP handlers.
type SessionStore interface {
	CreateSession(ctx context.Context, sess store.Session) (store.Session, error)
	GetSession(ctx context.Context, id string) (store.Session, error)
	ListSessions(ctx context.Context, filter store.SessionListFilter) (store.SessionListPage, error)
	UpdateSession(ctx context.Context, id string, patch store.SessionPatch) (store.Session, error)
	DeleteSession(ctx context.Context, id string) (store.DeleteSessionResult, error)
	ImportChats(ctx context.Context, sessions []store.Session, messagesBySession map[string][]store.Message, partsByMsg map[string][]store.MessagePart, skipExisting bool) (store.ImportResult, error)
	PutBlob(ctx context.Context, purpose store.BlobPurpose, mime, name string, data []byte) (store.Blob, error)
	GetBlobRange(ctx context.Context, sha256Hex string, offset, limit int64) (store.Blob, []byte, error)
	SweepUnreferencedBlobs(ctx context.Context, createdBefore time.Time) ([]string, error)
	ListSessionAllowRules(ctx context.Context, sessionID string) ([]store.SessionAllowRule, error)
	DeleteSessionAllowRule(ctx context.Context, sessionID, ruleID string) error
	ListWorkspaceAllowRules(ctx context.Context, workspacePath string) ([]store.WorkspaceAllowRule, error)
	DeleteWorkspaceAllowRule(ctx context.Context, workspacePath, ruleID string) error
}

// LoopController is the narrow agent loop contract required by HTTP and SSE handlers.
type LoopController interface {
	StartTurn(ctx context.Context, sessionID string, req loop.TurnRequest) (loop.TurnInfo, error)
	ContinuePaused(ctx context.Context, sessionID string, extraSteps int) (loop.TurnInfo, error)
	StopSession(ctx context.Context, sessionID string) (bool, error)
	CompactNow(ctx context.Context, sessionID string, keepTailCount int) (store.Compaction, bool, error)
	ResolveApproval(ctx context.Context, approvalID string, decision store.ApprovalStatus, scope, persist string) (store.ApprovalView, error)
	AnswerQuestion(ctx context.Context, questionID, answer, selectedOption string) (store.UserQuestion, error)
	ResolveSecretRequest(ctx context.Context, sessionID, reqID string, res loop.SecretRequestResolution) (store.SecretRequest, error)
	GrantSessionSecret(sessionID, name string)
	StopSubagent(ctx context.Context, runID string) (store.AgentRun, error)
	RetrySubagentBranch(ctx context.Context, runID string) (loop.SubagentRetryDTO, error)
	MergeSubagent(ctx context.Context, runID string, force bool) (store.AgentRun, loop.SubagentMergeDTO, error)
	DiscardSubagent(ctx context.Context, runID string) (store.AgentRun, error)
	SubagentDiff(ctx context.Context, runID string) (loop.SubagentDiffDTO, error)
	ListSessionProcesses(sessionID string) []loop.ProcessDTO
	ReadSessionProcessOutput(sessionID, procID string, offset int64, maxBytes int) (loop.ProcessOutputDTO, error)
	KillSessionProcess(ctx context.Context, sessionID, procID string) (loop.ProcessDTO, error)
	UndoToolRun(ctx context.Context, toolRunID string, force bool) (loop.UndoResult, error)
	UndoLastTurn(ctx context.Context, sessionID string, force bool) (loop.UndoTurnResult, error)
	SessionSnapshot(ctx context.Context, sessionID string) (loop.SessionSnapshot, error)
	ActiveRunCount() int
	PendingApprovalCount() int
	Subscribe(ctx context.Context, sessionID string, afterSeq *uint64) (<-chan loop.Event, uint64, bool, func())
	SnapshotSeq(sessionID string) uint64
	SubscribeGlobal(ctx context.Context, afterSeq *uint64) (<-chan loop.Event, uint64, bool, func())
	GlobalSnapshotSeq() uint64
	DropSession(sessionID string)
	ReleaseWorkspaceLock(workspacePath string)
}

// SettingsController exposes immutable settings reads and ergonomic HTTP patching.
type SettingsController interface {
	Get() config.Settings
	PatchErgonomic(ctx context.Context, patch config.SettingsPatch) (config.Settings, error)
}

// EngineHealthClient exposes upstream Qwegn engine readiness, sidecar status, and Vault roots.
type EngineHealthClient interface {
	Info(ctx context.Context) (engine.EngineInfo, error)
	DecisionStatus(ctx context.Context) (engine.DecisionStatus, error)
	EngineSettings(ctx context.Context) (engine.EngineSettingsSnapshot, error)
}

// ProjectStore exposes workspace-inherited Project grouping persistence.
type ProjectStore interface {
	CreateProject(ctx context.Context, p store.Project) (store.Project, error)
	GetProject(ctx context.Context, id string) (store.Project, error)
	ListProjects(ctx context.Context) ([]store.ProjectSummary, error)
	ListProjectSessionIDs(ctx context.Context, projectID string) ([]string, error)
	UpdateProject(ctx context.Context, id string, patch store.ProjectPatch) (store.Project, error)
	DeleteProject(ctx context.Context, id string) (store.DeleteProjectResult, error)
}

// MCPHealthProbe checks curated Qwegn MCP availability.
type MCPHealthProbe interface {
	Health(ctx context.Context) (ready bool, curatedTools []string)
}

// MCPCatalog exposes live per-server MCP status and manual reconnection.
type MCPCatalog interface {
	ServerStatuses(ctx context.Context) []config.MCPServerStatus
	Reconnect(ctx context.Context, name string) (config.MCPServerStatus, error)
	Reload(ctx context.Context, externals []config.ExternalMCPServerConfig) []config.MCPServerStatus
}

// ListenMode selects Unix domain socket (supervised) or loopback TCP (standalone) transport.
type ListenMode uint8

const (
	ListenUnknown ListenMode = iota
	ListenUnixSocket
	ListenLoopbackTCP
)

// ListenConfig configures listener binding, bearer auth, and SSE connection quota.
type ListenConfig struct {
	Mode        ListenMode
	Address     string
	AuthToken   string
	MaxSSEConns int
}

// Deps supplies all collaborators required to construct Server.
type Deps struct {
	Listen       ListenConfig
	Loop         LoopController
	Store        SessionStore
	Vault        *vault.Manager
	Projects     ProjectStore
	Settings     SettingsController
	Engine       EngineHealthClient
	MCPProbe     MCPHealthProbe
	MCPCatalog   MCPCatalog
	MCPConfigDir string
	Skills       *config.SkillCatalog
	UI           http.Handler
	DataDir      string
	HomeDir      string
	Version      string
	Logger       *slog.Logger
}

// Option customizes Server construction.
type Option func(*Server) error

// WithSSEKeepalive overrides the SSE keepalive ticker interval (primarily for tests).
func WithSSEKeepalive(d time.Duration) Option {
	return func(s *Server) error {
		if d <= 0 {
			return errors.New("server: sse keepalive interval must be positive")
		}
		s.sseKeepalive = d
		return nil
	}
}

// WithWorkspacePicker overrides the OS directory picker handler (primarily for unit tests).
func WithWorkspacePicker(fn WorkspacePickerFunc) Option {
	return func(s *Server) error {
		if fn == nil {
			return errors.New("server: workspace picker must not be nil")
		}
		s.pickerFn = fn
		return nil
	}
}

// AutomationController is the narrow automation engine contract required by HTTP routes.
type AutomationController interface {
	StatusSummary(ctx context.Context) automation.StatusSummary
	Validate(draft automation.DraftInput) automation.ValidateDraftResult
	List(ctx context.Context, workspacePath string) ([]store.Automation, error)
	GetDetail(ctx context.Context, id string) (automation.AutomationDetail, error)
	Create(ctx context.Context, draft automation.DraftInput) (store.Automation, error)
	Update(ctx context.Context, id string, patch store.AutomationPatch) (store.Automation, bool, error)
	Enable(ctx context.Context, id, expectedSpecSHA256 string) (store.Automation, error)
	Disable(ctx context.Context, id string) (store.Automation, error)
	Delete(ctx context.Context, id string) error
	RunNow(ctx context.Context, id string) (store.AutomationRun, error)
	CancelRun(ctx context.Context, automationID, runID string) error
	ListRuns(ctx context.Context, automationID string, limit int) ([]store.AutomationRun, error)
	GetRunDetail(ctx context.Context, runID string) (automation.RunDetail, error)
	ListGrants(ctx context.Context, automationID string) ([]store.AutomationGrant, error)
	PromoteGrant(ctx context.Context, automationID, grantID string) error
	DeleteGrant(ctx context.Context, automationID, grantID string) error
	RotateWebhookSecret(ctx context.Context, id string) (string, int, error)
	DeriveWebhookSecret(ctx context.Context, id string) (string, error)
	HandleWebhook(ctx context.Context, req automation.WebhookRequest) (automation.WebhookResult, error)
	StartDryRun(ctx context.Context, id string) (automation.DryRunStartResult, error)
	NotifySystemWake()
	UpdatePowerState(lowPower bool)
}

// WithAutomations wires an AutomationController into the HTTP server.
func WithAutomations(ctrl AutomationController) Option {
	return func(s *Server) error {
		s.automations = ctrl
		return nil
	}
}

// Server serves /v1/agent/* and /ui/agent/* over 0o600 UDS or loopback TCP.
type Server struct {
	listen       ListenConfig
	loop         LoopController
	automations  AutomationController
	store        SessionStore
	vault        *vault.Manager
	projects     ProjectStore
	settings     SettingsController
	engine       EngineHealthClient
	mcpProbe     MCPHealthProbe
	mcpCatalog   MCPCatalog
	mcpConfigDir string
	skills       *config.SkillCatalog
	uiHandler    http.Handler
	dataDir      string
	homeDir      string
	version      string
	logger       *slog.Logger
	nowFn        func() time.Time
	startedAt    time.Time

	handler         http.Handler
	sseKeepalive    time.Duration
	activeSSE       atomic.Int64
	activeGlobalSSE atomic.Int64
	pickerFn        WorkspacePickerFunc
	pickingDir      atomic.Bool

	shutdownOnce sync.Once
	shutdownCh   chan struct{}
	bgWG         sync.WaitGroup

	mu          sync.Mutex
	mcpConfigMu sync.Mutex
	httpServer  *http.Server
	boundSock   string
}

// New constructs a hardened HTTP/SSE Server.
func New(deps Deps, opts ...Option) (*Server, error) {
	if err := validateServerDeps(deps); err != nil {
		return nil, err
	}
	if deps.Listen.MaxSSEConns <= 0 {
		deps.Listen.MaxSSEConns = defaultMaxSSEConns
	}
	uiHandler := deps.UI
	if uiHandler == nil {
		uiHandler = ui.Handler()
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	version := deps.Version
	if version == "" {
		version = "0.1.0"
	}

	nowFn := func() time.Time { return time.Now().UTC() }
	projStore, _ := deps.Projects, error(nil)
	if projStore == nil {
		projStore, _ = deps.Store.(ProjectStore)
	}
	mcpCat := deps.MCPCatalog
	if mcpCat == nil {
		mcpCat, _ = deps.MCPProbe.(MCPCatalog)
	}
	mcpConfigDir := resolveMCPConfigDir(deps.MCPConfigDir, deps.DataDir)
	skills := deps.Skills
	if skills == nil {
		skills = config.NewSkillCatalog()
	}
	s := &Server{
		listen:       deps.Listen,
		loop:         deps.Loop,
		store:        deps.Store,
		vault:        deps.Vault,
		projects:     projStore,
		settings:     deps.Settings,
		engine:       deps.Engine,
		mcpProbe:     deps.MCPProbe,
		mcpCatalog:   mcpCat,
		mcpConfigDir: mcpConfigDir,
		skills:       skills,
		uiHandler:    uiHandler,
		dataDir:      deps.DataDir,
		homeDir:      deps.HomeDir,
		version:      version,
		logger:       logger,
		nowFn:        nowFn,
		startedAt:    nowFn(),
		sseKeepalive: defaultSSEKeepaliveInterval,
		pickerFn:     pickDirectoryNative,
		shutdownCh:   make(chan struct{}),
	}
	for _, opt := range opts {
		if err := opt(s); err != nil {
			return nil, err
		}
	}

	mux := http.NewServeMux()
	s.registerRoutes(mux)
	s.handler = s.wrapMiddleware(mux)
	return s, nil
}

func resolveMCPConfigDir(explicit, dataDir string) string {
	if explicit != "" || dataDir == "" {
		return explicit
	}
	cleanData := filepath.Clean(dataDir)
	if filepath.Base(cleanData) == "agent" {
		return filepath.Dir(cleanData)
	}
	return cleanData
}

func validateServerDeps(deps Deps) error {
	switch {
	case deps.Listen.Mode != ListenUnixSocket && deps.Listen.Mode != ListenLoopbackTCP:
		return errors.New("server: listen mode must be ListenUnixSocket or ListenLoopbackTCP")
	case deps.Listen.AuthToken == "":
		return errors.New("server: auth token must not be empty")
	case deps.Loop == nil:
		return errors.New("server: loop controller must not be nil")
	case deps.Store == nil:
		return errors.New("server: session store must not be nil")
	case deps.Settings == nil:
		return errors.New("server: settings controller must not be nil")
	default:
		return nil
	}
}

// Handler returns the middleware-wrapped http.Handler (useful for httptest integration tests).
func (s *Server) Handler() http.Handler {
	return s.handler
}

// ListenAndServe binds the configured 0o600 UDS or loopback TCP listener and serves until ctx cancels or Shutdown is called.
func (s *Server) ListenAndServe(ctx context.Context) error {
	ln, boundSock, err := s.openListener(ctx)
	if err != nil {
		return err
	}

	httpSrv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: defaultReadHeaderTime,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	s.mu.Lock()
	s.httpServer = httpSrv
	s.boundSock = boundSock
	s.mu.Unlock()

	defer func() {
		if boundSock != "" {
			_ = os.Remove(boundSock)
		}
	}()

	stopWatch := context.AfterFunc(ctx, func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = s.Shutdown(shutCtx)
	})
	defer stopWatch()

	err = httpSrv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown closes active SSE streams, drains in-flight HTTP requests, waits for background GC, and unlinks UDS sockets.
func (s *Server) Shutdown(ctx context.Context) error {
	s.shutdownOnce.Do(func() {
		close(s.shutdownCh)
	})

	s.mu.Lock()
	httpSrv := s.httpServer
	boundSock := s.boundSock
	s.boundSock = ""
	s.mu.Unlock()

	var shutErr error
	if httpSrv != nil {
		shutErr = httpSrv.Shutdown(ctx)
	}

	bgDone := make(chan struct{})
	go func() {
		s.bgWG.Wait()
		close(bgDone)
	}()
	select {
	case <-bgDone:
	case <-ctx.Done():
	}

	if boundSock != "" {
		_ = os.Remove(boundSock)
	}
	return shutErr
}

func (s *Server) openListener(ctx context.Context) (net.Listener, string, error) {
	switch s.listen.Mode {
	case ListenUnixSocket:
		return s.openUnixListener(ctx)
	case ListenLoopbackTCP:
		return s.openTCPListener(ctx)
	default:
		return nil, "", errors.New("server: unsupported listen mode")
	}
}

func (s *Server) openUnixListener(ctx context.Context) (net.Listener, string, error) {
	sockPath := filepath.Clean(s.listen.Address)
	if sockPath == "" || sockPath == "." {
		return nil, "", errors.New("server: unix socket path must not be empty")
	}
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o700); err != nil {
		return nil, "", fmt.Errorf("server: create socket directory: %w", err)
	}
	if err := removeStaleSocket(sockPath); err != nil {
		return nil, "", err
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "unix", sockPath)
	if err != nil {
		return nil, "", fmt.Errorf("server: listen unix %q: %w", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return nil, "", fmt.Errorf("server: chmod socket %q: %w", sockPath, err)
	}
	return ln, sockPath, nil
}

func removeStaleSocket(sockPath string) error {
	// Safe unlink: check Lstat and remove ONLY if existing entry is a real ModeSocket (never symlinks/files).
	info, err := os.Lstat(sockPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("server: lstat socket %q: %w", sockPath, err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("server: refusing to unlink non-socket path %q", sockPath)
	}
	if err := os.Remove(sockPath); err != nil {
		return fmt.Errorf("server: remove stale socket %q: %w", sockPath, err)
	}
	return nil
}

func (s *Server) openTCPListener(ctx context.Context) (net.Listener, string, error) {
	if _, _, err := config.ValidateLoopbackListenAddr(s.listen.Address); err != nil {
		return nil, "", fmt.Errorf("server: %w", err)
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", s.listen.Address)
	if err != nil {
		return nil, "", fmt.Errorf("server: listen tcp %q: %w", s.listen.Address, err)
	}
	return ln, "", nil
}
