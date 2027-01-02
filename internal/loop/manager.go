package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/policy"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
	"github.com/qwegnai/qwegn-agent/internal/vault"
)

const defaultContextBudget = 32768

var (
	// ErrSessionBusy reports an active running/awaiting_approval turn blocking a conflicting mutation.
	ErrSessionBusy = errors.New("loop: session already has an active run")
	// ErrSessionArchived reports a mutation attempted on an archived session (unarchive first).
	ErrSessionArchived = errors.New("loop: session is archived")
	// ErrSessionNotPaused reports POST .../continue invoked on a non-paused session.
	ErrSessionNotPaused = errors.New("loop: session is not paused")
	// ErrApprovalExpired reports an approval gate that expired or is no longer pending.
	ErrApprovalExpired = errors.New("loop: approval expired or not pending")
	// ErrIdempotencyConflict reports reuse of idempotency_key with a different turn payload.
	ErrIdempotencyConflict = errors.New("loop: idempotency key reused with different payload")
	// ErrInvalidTurnInput reports malformed or empty turn input or attachment violations.
	ErrInvalidTurnInput = errors.New("loop: invalid turn input")
	// ErrUndoDrift reports a SHA-256 hash mismatch during UndoToolRun.
	ErrUndoDrift = errors.New("loop: file hash drifted since edit")
	// ErrUndoUnsupported reports Undo requested for a non-edit_file or already undone run.
	ErrUndoUnsupported = errors.New("loop: tool run cannot be undone")
	// ErrApproveSessionNotAllowed reports approve_session on a command/red-line that forbids session rules.
	ErrApproveSessionNotAllowed = errors.New("loop: approve_session is not permitted for this approval")
)

// TurnRequest carries user input and optional per-message sampling overrides for StartTurn.
type TurnRequest struct {
	Content        string
	Attachments    []AttachmentInput
	ContextRefs    []ContextRef
	IdempotencyKey string
	Sampling       *SamplingParams
}

// TurnInfo summarizes an accepted turn or resumed paused run.
type TurnInfo struct {
	TurnID       string
	SessionID    string
	SessionTitle string
	UserMessage  store.Message
	UserParts    []store.MessagePart
	SnapshotSeq  uint64
}

// LiveTurnSnapshot captures in-flight streaming turn progress for reload hydration.
type LiveTurnSnapshot struct {
	TurnID           string
	Step             int
	Reasoning        string
	Content          string
	ActiveToolRunIDs []string
	StartedAt        time.Time
}

// SessionSnapshot captures the complete session state for GET /v1/agent/sessions/:id.
type SessionSnapshot struct {
	Session               store.Session
	ActiveWorktreePath    string // Linked-worktree path the session most recently ran run_shell inside ("" when none).
	Messages              []store.Message
	PartsByMessage        map[string][]store.MessagePart
	ToolRuns              []store.ToolRun
	PendingApprovals      []store.ApprovalView
	PendingQuestions      []store.UserQuestion
	PendingSecretRequests []store.SecretRequest
	Plan                  *store.SessionPlan
	Processes             []ProcessDTO
	Subagents             []store.AgentRun
	AgentEdges            []store.AgentEdge
	Compactions           []store.Compaction
	LiveTurn              *LiveTurnSnapshot
	SnapshotSeq           uint64
	RingOldestSeq         uint64
	ContextTokens         int
	ContextBudget         int
	ArtifactCount         int
}

// SessionStore is the narrow store contract consumed by Manager.
type SessionStore interface {
	CreateSession(ctx context.Context, sess store.Session) (store.Session, error)
	GetSession(ctx context.Context, id string) (store.Session, error)
	UpdateSession(ctx context.Context, id string, patch store.SessionPatch) (store.Session, error)
	UpdateSessionStatus(ctx context.Context, id string, status store.SessionStatus, pauseReason store.PauseReason, interruptedOnRestart *bool) error
	UpdateSessionQwgSessionID(ctx context.Context, id, qwgSessionID string) error
	UpdateSessionTokens(ctx context.Context, id string, inputDelta, outputDelta, cacheReadDelta, lastPromptTokens int) error
	IncrementSummaryFiles(ctx context.Context, id string, delta int) error
	AppendMessage(ctx context.Context, msg store.Message, parts []store.MessagePart) (store.Message, error)
	ListMessages(ctx context.Context, sessionID string) ([]store.Message, map[string][]store.MessagePart, error)
	CloneActiveMessages(ctx context.Context, srcSessionID, dstSessionID string) (int, error)
	DeleteMessagesFromSeq(ctx context.Context, sessionID string, fromSeq int) (int, error)
	CreateToolRun(ctx context.Context, run store.ToolRun) (store.ToolRun, error)
	UpdateToolRun(ctx context.Context, run store.ToolRun) error
	GetToolRun(ctx context.Context, id string) (store.ToolRun, error)
	ListToolRuns(ctx context.Context, sessionID string) ([]store.ToolRun, error)
	MarkToolRunUndone(ctx context.Context, id string, undoneAt time.Time) error
	CreateApproval(ctx context.Context, ap store.Approval) (store.Approval, error)
	GetApprovalView(ctx context.Context, id string) (store.ApprovalView, error)
	ResolveApproval(ctx context.Context, id string, decision store.ApprovalStatus, resolvedAt time.Time) (store.ApprovalView, error)
	CancelPendingApproval(ctx context.Context, id string, cancelledAt time.Time) error
	ListPendingApprovals(ctx context.Context, sessionID string) ([]store.ApprovalView, error)
	ListPendingApprovalsForSubtree(ctx context.Context, sessionID string) ([]store.ApprovalView, error)
	CreateAgentRun(ctx context.Context, run store.AgentRun) (store.AgentRun, error)
	UpdateAgentRun(ctx context.Context, run store.AgentRun) error
	GetAgentRun(ctx context.Context, id string) (store.AgentRun, error)
	ListAgentRuns(ctx context.Context, parentSessionID string) ([]store.AgentRun, error)
	ListAgentRunsByGroup(ctx context.Context, parentSessionID, groupID string) ([]store.AgentRun, error)
	CreateAgentEdge(ctx context.Context, edge store.AgentEdge) (store.AgentEdge, error)
	ListAgentEdges(ctx context.Context, parentSessionID string) ([]store.AgentEdge, error)
	UpsertSessionPlan(ctx context.Context, plan store.SessionPlan) (store.SessionPlan, error)
	GetSessionPlan(ctx context.Context, sessionID string) (store.SessionPlan, bool, error)
	CreateUserQuestion(ctx context.Context, q store.UserQuestion) (store.UserQuestion, error)
	GetUserQuestion(ctx context.Context, id string) (store.UserQuestion, error)
	AnswerUserQuestion(ctx context.Context, id, answerText, selectedOpt string, answeredAt time.Time) (store.UserQuestion, error)
	ResolveUserQuestionStatus(ctx context.Context, id string, status store.QuestionStatus, resolvedAt time.Time) (store.UserQuestion, error)
	ListPendingUserQuestions(ctx context.Context, sessionID string) ([]store.UserQuestion, error)
	AddSessionAllowRule(ctx context.Context, rule store.SessionAllowRule) error
	ListSessionAllowRules(ctx context.Context, sessionID string) ([]store.SessionAllowRule, error)
	AddWorkspaceAllowRule(ctx context.Context, rule store.WorkspaceAllowRule) error
	ListWorkspaceAllowRules(ctx context.Context, workspacePath string) ([]store.WorkspaceAllowRule, error)
	ListSessionApprovals(ctx context.Context, sessionID string) ([]store.ApprovalView, error)
	CommitCompaction(ctx context.Context, sessionID string, summarizedMsgIDs, droppedMsgIDs []string, c store.Compaction) (store.Compaction, error)
	LatestCompaction(ctx context.Context, sessionID string) (store.Compaction, bool, error)
	ListCompactions(ctx context.Context, sessionID string) ([]store.Compaction, error)
	PutBlob(ctx context.Context, purpose store.BlobPurpose, mime, name string, data []byte) (store.Blob, error)
	GetBlob(ctx context.Context, sha256Hex string) (store.Blob, []byte, error)
	BlobOwnedBySession(ctx context.Context, sessionID, sha256Hex string) (bool, error)
}

// EngineClient is the narrow engine contract consumed by Manager.
type EngineClient interface {
	Info(ctx context.Context) (engine.EngineInfo, error)
	StreamChat(ctx context.Context, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error
	Compact(ctx context.Context, req engine.CompactRequest) (engine.CompactResponse, error)
}

// PolicyEvaluator authorizes tool calls before execution.
type PolicyEvaluator interface {
	Evaluate(ctx context.Context, req policy.EvalRequest) (policy.EvalResult, error)
}

// ToolExecutor exposes frozen tool schemas and executes authorized tool calls.
type ToolExecutor interface {
	FrozenDefinitions() []engine.ToolDef
	Get(name string) (tools.Tool, bool)
	Execute(ctx context.Context, env tools.ExecEnv, name string, args json.RawMessage) (tools.BudgetedOutput, error)
}

// Deps supplies all collaborators required by Manager.
type Deps struct {
	Store        SessionStore
	Settings     policy.SettingsProvider
	Engine       EngineClient
	Policy       PolicyEvaluator
	Broker       *policy.ApprovalBroker
	Processes    *sandbox.ProcessManager
	Tools        ToolExecutor
	Vault        *vault.Manager
	Skills       *config.SkillCatalog
	Hub          *EventHub
	DataDir      string
	AgentDataDir string // Optional canonical ~/.qwg/ root; defaults to filepath.Dir(DataDir).
	RealHomeDir  string // Optional canonical $HOME; defaults to os.UserHomeDir().
	Logger       *slog.Logger
}

// Option customizes Manager construction.
type Option func(*Manager) error

// WithClock overrides the clock used by Manager (primarily for deterministic tests).
func WithClock(fn func() time.Time) Option {
	return func(m *Manager) error {
		if fn == nil {
			return errors.New("loop: clock function must not be nil")
		}
		m.nowFn = fn
		return nil
	}
}

// WithQuestionTTL overrides the timeout duration for ask_user prompts (primarily for tests).
func WithQuestionTTL(d time.Duration) Option {
	return func(m *Manager) error {
		if d <= 0 {
			return errors.New("loop: question TTL must be positive")
		}
		m.questionTTLOverride = d
		return nil
	}
}

type pendingApprovalMeta struct {
	canApproveSession bool
	allowPattern      string
	scopes            []policy.ApprovalScope
	toolName          string
}

type latchedEffortEntry struct {
	modelID          string
	compactionID     string
	configuredEffort string
	resolvedEffort   string
}

type activeRun struct {
	turnID          string
	sessionID       string
	parentSessionID string
	subagentRunID   string
	subagentRole    store.AgentRole
	subagentDepth   int
	forkedPrefix    bool
	allowedTools    []string
	turnSampling    *SamplingParams
	ap              *autopilotState
	unattended      bool
	autopilot       bool
	grants          []store.SessionAllowRule
	boundSecrets    []string
	automationID    string
	redactor        *vault.SessionRedactor
	onActivity      func()
	tokenCapIn      int // 0 = unbounded; delta budget vs tokenBaseIn
	tokenCapOut     int // 0 = unbounded; delta budget vs tokenBaseOut
	tokenBaseIn     int // session TokensInput snapshot at turn start
	tokenBaseOut    int // session TokensOutput snapshot at turn start
	tokenUsedIn     atomic.Int64
	tokenUsedOut    atomic.Int64
	groupBudget     *groupTokenBudget // optional atomic shared budget across parallel DAG nodes
	finishCode      string
	finishText      string
	cancel          context.CancelFunc
	done            chan struct{}
	stopReason      atomic.Value // "user_stop" | "shutdown"

	mu                sync.Mutex
	step              int
	reasoning         strings.Builder
	content           strings.Builder
	activeToolOrder   []string
	steers            []string
	stepNudges        []string
	retryBoost        bool
	skillNotice       string
	skillNoticeSeq    uint64
	skillNoticeSkills []config.SkillEntry
	startedAt         time.Time
}

func (r *activeRun) snapshot() *LiveTurnSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make([]string, len(r.activeToolOrder))
	copy(ids, r.activeToolOrder)
	return &LiveTurnSnapshot{
		TurnID:           r.turnID,
		Step:             r.step,
		Reasoning:        r.reasoning.String(),
		Content:          r.content.String(),
		ActiveToolRunIDs: ids,
		StartedAt:        r.startedAt,
	}
}

func (r *activeRun) addActiveTool(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.activeToolOrder = append(r.activeToolOrder, id)
}

func (r *activeRun) removeActiveTool(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.activeToolOrder[:0]
	for _, existing := range r.activeToolOrder {
		if existing != id {
			out = append(out, existing)
		}
	}
	r.activeToolOrder = out
}

func (r *activeRun) pushSteer(msg string) {
	if r == nil || strings.TrimSpace(msg) == "" {
		return
	}
	r.mu.Lock()
	r.steers = append(r.steers, msg)
	r.mu.Unlock()
}

func (r *activeRun) peekSteers() []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.steers) == 0 {
		return nil
	}
	out := make([]string, len(r.steers))
	copy(out, r.steers)
	return out
}

func (r *activeRun) consumeSteers(count int) {
	if r == nil || count <= 0 {
		return
	}
	r.mu.Lock()
	if count >= len(r.steers) {
		r.steers = nil
	} else {
		r.steers = append([]string(nil), r.steers[count:]...)
	}
	r.mu.Unlock()
}

func (r *activeRun) pushStepNudge(msg string) {
	if r == nil || strings.TrimSpace(msg) == "" {
		return
	}
	r.mu.Lock()
	r.stepNudges = append(r.stepNudges, msg)
	r.mu.Unlock()
}

func (r *activeRun) peekStepNudges() []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.stepNudges) == 0 {
		return nil
	}
	out := make([]string, len(r.stepNudges))
	copy(out, r.stepNudges)
	return out
}

func (r *activeRun) clearStepNudges() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.stepNudges = nil
	r.mu.Unlock()
}

func (r *activeRun) setRetrySamplingBoost(v bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.retryBoost = v
	r.mu.Unlock()
}

func (r *activeRun) hasRetrySamplingBoost() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.retryBoost
}

func (r *activeRun) setSkillNotice(msg string, skills []config.SkillEntry) {
	if r == nil || strings.TrimSpace(msg) == "" {
		return
	}
	r.mu.Lock()
	r.skillNotice = msg
	r.skillNoticeSeq++
	r.skillNoticeSkills = slices.Clone(skills)
	r.mu.Unlock()
}

func (r *activeRun) peekSkillNotice() (msg string, seq uint64, skills []config.SkillEntry) {
	if r == nil {
		return "", 0, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.skillNotice, r.skillNoticeSeq, slices.Clone(r.skillNoticeSkills)
}

func (r *activeRun) clearSkillNotice() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.skillNotice = ""
	r.skillNoticeSkills = nil
	r.skillNoticeSeq++
	r.mu.Unlock()
}

func (r *activeRun) consumeSkillNotice(seq uint64) bool {
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.skillNoticeSeq != seq {
		return false
	}
	r.skillNotice = ""
	r.skillNoticeSkills = nil
	return true
}

// Manager orchestrates decoupled session turns, approvals, compaction, undo, and live SSE streaming.
type Manager struct {
	store                SessionStore
	settings             policy.SettingsProvider
	engine               EngineClient
	policy               PolicyEvaluator
	broker               *policy.ApprovalBroker
	qBroker              *questionBroker
	sBroker              *secretRequestBroker
	processes            *sandbox.ProcessManager
	subagents            *subagentCoordinator
	tools                ToolExecutor
	vault                *vault.Manager
	skills               *config.SkillCatalog
	hub                  *EventHub
	automationHandler    atomic.Pointer[AutomationToolHandler]
	mcpServersHandler    atomic.Pointer[MCPServersToolHandler]
	dataDir              string
	agentDataDir         string
	realHomeDir          string
	logger               *slog.Logger
	nowFn                func() time.Time
	questionTTLOverride  time.Duration
	secretReqTTLOverride time.Duration

	wg sync.WaitGroup

	// shutdownCh is closed exactly once by Shutdown. Detached manual compaction work
	// cancels itself via a watcher goroutine when this closes (spec 01 §5: never store
	// context.Context in structs).
	shutdownCh   chan struct{}
	shutdownOnce sync.Once

	mu                  sync.Mutex
	closed              bool
	activeRuns          map[string]*activeRun
	busySessions        map[string]struct{}
	pendingMeta         map[string]pendingApprovalMeta
	skillSessions       map[string]*sessionSkillState
	instructionSessions map[string]*sessionInstructionState
	latchedEfforts      map[string]latchedEffortEntry
	sessionSecretGrants map[string]map[string]struct{}
	wsLocks             map[string]*sync.RWMutex
	artifactMu          sync.Mutex
	artifactLocks       map[string]*sync.Mutex
	artifactWarned      map[string]bool
	idem                *idempotencyCache
	worktreeMu          sync.Mutex
	activeWorktrees     map[string]string
	queueMu             sync.Mutex
	queueLaunchMu       sync.Mutex
	queues              map[string][]*QueuedMessage
}

func validateManagerDeps(deps Deps) error {
	switch {
	case deps.Store == nil:
		return errors.New("loop: store must not be nil")
	case deps.Settings == nil:
		return errors.New("loop: settings provider must not be nil")
	case deps.Engine == nil:
		return errors.New("loop: engine client must not be nil")
	case deps.Policy == nil:
		return errors.New("loop: policy evaluator must not be nil")
	case deps.Tools == nil:
		return errors.New("loop: tool executor must not be nil")
	case deps.DataDir == "":
		return errors.New("loop: dataDir must not be empty")
	default:
		return nil
	}
}

// NewManager constructs a decoupled agent loop Manager.
func NewManager(deps Deps, opts ...Option) (*Manager, error) {
	if err := validateManagerDeps(deps); err != nil {
		return nil, err
	}

	hub := deps.Hub
	if hub == nil {
		hub = NewEventHub(DefaultEventRingCapacity)
	}
	broker := deps.Broker
	if broker == nil {
		ttlSec := deps.Settings.Get().Locked.ApprovalTTLSeconds
		broker = policy.NewApprovalBroker(time.Duration(ttlSec) * time.Second)
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	agentDataDir := deps.AgentDataDir
	if agentDataDir == "" {
		agentDataDir = filepath.Dir(filepath.Clean(deps.DataDir))
	}
	realHome := deps.RealHomeDir
	if realHome == "" {
		realHome, _ = os.UserHomeDir()
	}

	skills := deps.Skills
	if skills == nil {
		skills = config.NewSkillCatalog()
	}
	m := &Manager{
		store:               deps.Store,
		settings:            deps.Settings,
		engine:              deps.Engine,
		policy:              deps.Policy,
		broker:              broker,
		qBroker:             newQuestionBroker(),
		sBroker:             newSecretRequestBroker(),
		processes:           deps.Processes,
		tools:               deps.Tools,
		vault:               deps.Vault,
		skills:              skills,
		hub:                 hub,
		dataDir:             filepath.Clean(deps.DataDir),
		agentDataDir:        filepath.Clean(agentDataDir),
		realHomeDir:         realHome,
		logger:              logger,
		nowFn:               func() time.Time { return time.Now().UTC() },
		activeRuns:          make(map[string]*activeRun),
		busySessions:        make(map[string]struct{}),
		pendingMeta:         make(map[string]pendingApprovalMeta),
		skillSessions:       make(map[string]*sessionSkillState),
		instructionSessions: make(map[string]*sessionInstructionState),
		latchedEfforts:      make(map[string]latchedEffortEntry),
		sessionSecretGrants: make(map[string]map[string]struct{}),
		wsLocks:             make(map[string]*sync.RWMutex),
		activeWorktrees:     make(map[string]string),
		queues:              make(map[string][]*QueuedMessage),
		shutdownCh:          make(chan struct{}),
	}
	m.subagents = newSubagentCoordinator(m)
	for _, opt := range opts {
		if err := opt(m); err != nil {
			return nil, err
		}
	}
	m.idem = newIdempotencyCache(m.nowFn)
	return m, nil
}

// StartTurn validates and persists the user message and spawns a decoupled agent turn goroutine.
func (m *Manager) StartTurn(ctx context.Context, sessionID string, req TurnRequest) (TurnInfo, error) {
	info, _, err := m.startTurn(ctx, sessionID, req)
	return info, err
}

func (m *Manager) startTurn(ctx context.Context, sessionID string, req TurnRequest) (TurnInfo, *activeRun, error) {
	if err := validateTurnRequest(req); err != nil {
		return TurnInfo{}, nil, err
	}

	payloadHash := hashTurnRequest(req)
	if cached, hit, err := m.idem.lookup(sessionID, req.IdempotencyKey, payloadHash); err != nil {
		return TurnInfo{}, nil, err
	} else if hit {
		return cached, nil, nil
	}

	sess, err := m.verifySessionAcceptsTurn(ctx, sessionID)
	if err != nil {
		return TurnInfo{}, nil, err
	}

	run, turnCtx, err := m.claimActiveRun(sessionID)
	if err != nil {
		return TurnInfo{}, nil, err
	}
	if req.Sampling != nil {
		cp := *req.Sampling
		run.turnSampling = &cp
	}

	userMsg, parts, err := m.persistUserTurn(ctx, sessionID, req)
	if err != nil {
		m.abortActiveRun(sessionID, run)
		return TurnInfo{}, nil, err
	}

	maxSteps := 0
	autoTitle := m.maybeAutoCaptionSession(ctx, sess, userMsg.Seq, req)
	snapshotSeq := m.publishTurnStarted(sessionID, run, &userMsg, parts, autoTitle)

	info := TurnInfo{
		TurnID:       run.turnID,
		SessionID:    sessionID,
		SessionTitle: autoTitle,
		UserMessage:  userMsg,
		UserParts:    parts,
		SnapshotSeq:  snapshotSeq,
	}
	m.idem.put(sessionID, req.IdempotencyKey, payloadHash, info)

	m.wg.Go(func() {
		m.executeTurn(turnCtx, run, req.Content, maxSteps)
	})
	return info, run, nil
}

func validateTurnRequest(req TurnRequest) error {
	if strings.TrimSpace(req.Content) == "" && len(req.Attachments) == 0 && len(req.ContextRefs) == 0 {
		return fmt.Errorf("%w: content, context_refs, or attachments required", ErrInvalidTurnInput)
	}
	return validateIdempotencyKey(req.IdempotencyKey)
}

func (m *Manager) verifySessionAcceptsTurn(ctx context.Context, sessionID string) (store.Session, error) {
	sess, err := m.store.GetSession(ctx, sessionID)
	if err != nil {
		return store.Session{}, err
	}
	if sess.Status == store.SessionArchived {
		return store.Session{}, ErrSessionArchived
	}
	if sess.Status == store.SessionRunning || sess.Status == store.SessionAwaitingApproval {
		return store.Session{}, ErrSessionBusy
	}
	return sess, nil
}

func (m *Manager) persistUserTurn(ctx context.Context, sessionID string, req TurnRequest) (store.Message, []store.MessagePart, error) {
	parts, err := m.buildUserParts(ctx, sessionID, req)
	if err != nil {
		return store.Message{}, nil, err
	}
	userMsg, err := m.store.AppendMessage(ctx, store.Message{
		SessionID: sessionID,
		Role:      store.RoleUser,
	}, parts)
	if err != nil {
		return store.Message{}, nil, err
	}
	for i := range parts {
		parts[i].MessageID = userMsg.ID
	}
	interruptedFalse := false
	if err := m.store.UpdateSessionStatus(ctx, sessionID, store.SessionRunning, store.PauseReasonNone, &interruptedFalse); err != nil {
		return store.Message{}, nil, err
	}
	return userMsg, parts, nil
}

func (m *Manager) claimActiveRun(sessionID string) (*activeRun, context.Context, error) {
	return m.claimActiveRunWith(sessionID, nil)
}

func (m *Manager) claimActiveRunWith(sessionID string, configure func(*activeRun)) (*activeRun, context.Context, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, nil, ErrSessionBusy
	}
	if _, busy := m.activeRuns[sessionID]; busy {
		return nil, nil, ErrSessionBusy
	}
	if _, busy := m.busySessions[sessionID]; busy {
		return nil, nil, ErrSessionBusy
	}
	turnID := store.NewID()
	turnCtx, cancel := context.WithCancel(context.Background())
	run := &activeRun{
		turnID:    turnID,
		sessionID: sessionID,
		redactor:  vault.NewSessionRedactor(),
		cancel:    cancel,
		done:      make(chan struct{}),
		step:      1,
		startedAt: m.nowFn().UTC(),
	}
	if configure != nil {
		configure(run)
	}
	m.activeRuns[sessionID] = run
	return run, turnCtx, nil
}

func (m *Manager) tryReserveSession(sessionID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	if _, busy := m.activeRuns[sessionID]; busy {
		return false
	}
	if _, busy := m.busySessions[sessionID]; busy {
		return false
	}
	m.busySessions[sessionID] = struct{}{}
	return true
}

func (m *Manager) releaseSession(sessionID string) {
	m.mu.Lock()
	delete(m.busySessions, sessionID)
	m.mu.Unlock()
}

func (m *Manager) abortActiveRun(sessionID string, run *activeRun) {
	run.cancel()
	m.mu.Lock()
	if m.activeRuns[sessionID] == run {
		delete(m.activeRuns, sessionID)
		m.promoteUnconsumedSkillDeltaLocked(sessionID)
	}
	m.mu.Unlock()
	close(run.done)
}

func (m *Manager) resolveTurnUserInjected(ctx context.Context, sessionID string, req TurnRequest) string {
	sess, err := m.store.GetSession(ctx, sessionID)
	if err != nil {
		return ""
	}
	var injectedBlocks []string
	if delta := m.takePendingSkillDelta(sessionID, sess.WorkspacePath); delta != "" {
		injectedBlocks = append(injectedBlocks, delta)
	}
	if len(req.ContextRefs) > 0 {
		if refBlock, _ := m.resolveUserContextRefs(ctx, sess, req.ContextRefs); refBlock != "" {
			injectedBlocks = append(injectedBlocks, refBlock)
		}
	}
	if sel, ok := m.engine.(SkillSelector); ok {
		if skillBlock := selectTurnGlobalSkillsBlock(ctx, sel, m.skills, sess.WorkspacePath, m.realHomeDir, req.Content, req.ContextRefs); skillBlock != "" {
			injectedBlocks = append(injectedBlocks, skillBlock)
		}
	}
	return strings.Join(injectedBlocks, "\n\n")
}

func (m *Manager) buildUserParts(ctx context.Context, sessionID string, req TurnRequest) ([]store.MessagePart, error) {
	parts := make([]store.MessagePart, 0, 1+len(req.Attachments))
	injected := m.resolveTurnUserInjected(ctx, sessionID, req)
	payloadJSON := encodeUserPartPayload(req.ContextRefs, injected)
	if req.Content != "" || payloadJSON != nil {
		text := req.Content
		parts = append(parts, store.MessagePart{Kind: store.PartText, TextBody: &text, PayloadJSON: payloadJSON})
	}
	if len(req.Attachments) > 0 {
		attParts, err := decodeAndStoreAttachments(ctx, m.store, req.Attachments)
		if err != nil {
			return nil, err
		}
		parts = append(parts, attParts...)
	}
	for i := range parts {
		if parts[i].ID == "" {
			parts[i].ID = store.NewID()
		}
		parts[i].Seq = i + 1
	}
	return parts, nil
}

func (m *Manager) publishTurnStarted(
	sessionID string,
	run *activeRun,
	userMsg *store.Message,
	userParts []store.MessagePart,
	sessionTitle string,
) uint64 {
	userMsgSeq := 0
	if userMsg != nil {
		userMsgSeq = userMsg.Seq
	}
	payloadMap := map[string]any{
		"turn_id":          run.turnID,
		"user_message_seq": userMsgSeq,
		"step":             1,
	}
	if userMsg != nil && userMsg.ID != "" {
		payloadMap["user_message"] = ToMessageDTO(*userMsg, userParts)
	}
	if sessionTitle != "" {
		payloadMap["title"] = sessionTitle
	}
	startPayload, _ := json.Marshal(payloadMap)
	return m.hub.Publish(sessionID, Event{
		TurnID:    run.turnID,
		Type:      "turn.started",
		Payload:   startPayload,
		Timestamp: run.startedAt,
	})
}

// ContinuePaused resumes a paused session without appending a new user message.
func (m *Manager) ContinuePaused(ctx context.Context, sessionID string, extraSteps int) (TurnInfo, error) {
	sess, err := m.store.GetSession(ctx, sessionID)
	if err != nil {
		return TurnInfo{}, err
	}
	if sess.Status == store.SessionArchived {
		return TurnInfo{}, ErrSessionArchived
	}
	if sess.Status != store.SessionPaused {
		return TurnInfo{}, ErrSessionNotPaused
	}

	maxAllowed := ResolveEffectiveMaxSteps(sess.ParamsJSON, m.settings.Get())
	if extraSteps <= 0 || extraSteps > maxAllowed {
		extraSteps = maxAllowed
	}

	run, turnCtx, err := m.claimActiveRun(sessionID)
	if err != nil {
		return TurnInfo{}, err
	}

	interruptedFalse := false
	if err := m.store.UpdateSessionStatus(ctx, sessionID, store.SessionRunning, store.PauseReasonNone, &interruptedFalse); err != nil {
		m.abortActiveRun(sessionID, run)
		return TurnInfo{}, err
	}

	snapshotSeq := m.publishTurnStarted(sessionID, run, nil, nil, "")
	m.wg.Go(func() {
		m.executeTurn(turnCtx, run, "continue paused session", extraSteps)
	})

	return TurnInfo{
		TurnID:      run.turnID,
		SessionID:   sessionID,
		SnapshotSeq: snapshotSeq,
	}, nil
}

// StopSession explicitly cancels an active turn, its pending approval, and any running shell.
// Returns (stopped, error) idempotently when the session is already idle.
func (m *Manager) StopSession(ctx context.Context, sessionID string) (bool, error) {
	sess, err := m.store.GetSession(ctx, sessionID)
	if err != nil {
		return false, err
	}

	m.mu.Lock()
	run := m.activeRuns[sessionID]
	m.mu.Unlock()

	if run == nil {
		if sess.Status == store.SessionRunning || sess.Status == store.SessionAwaitingApproval {
			_ = m.store.UpdateSessionStatus(ctx, sessionID, store.SessionIdle, store.PauseReasonNone, nil)
			return true, nil
		}
		return false, nil
	}

	run.stopReason.CompareAndSwap(nil, "user_stop")
	run.cancel()
	m.broker.CancelSession(sessionID)
	m.qBroker.CancelSession(sessionID)
	m.subagents.CancelParent(sessionID)

	select {
	case <-run.done:
	case <-ctx.Done():
		return true, ctx.Err()
	}
	return true, nil
}

// CompactNow runs manual atomic-group compaction while sessionID is idle or paused.
// The bool return reports a noop: the session fit entirely inside the retained tail, so no
// compactions row was persisted and no message was summarized or dropped.
// The heavy compaction work runs on the manager lifecycle context instead of the caller's
// request context, so an HTTP client disconnect mid-compaction (e.g. the qwegine proxy's
// 30 s read timeout) can never abort or silently discard the commit; the result still
// reaches the UI via the compaction.completed SSE event and session hydration.
func (m *Manager) CompactNow(ctx context.Context, sessionID string, keepTailCount int) (store.Compaction, bool, error) {
	if !m.tryReserveSession(sessionID) {
		return store.Compaction{}, false, ErrSessionBusy
	}
	defer m.releaseSession(sessionID)

	sess, err := m.store.GetSession(ctx, sessionID)
	if err != nil {
		return store.Compaction{}, false, err
	}
	if sess.Status == store.SessionArchived {
		return store.Compaction{}, false, ErrSessionArchived
	}
	if sess.Status == store.SessionRunning || sess.Status == store.SessionAwaitingApproval {
		return store.Compaction{}, false, ErrSessionBusy
	}
	budget := m.probeContextBudget(ctx)
	// Detach the heavy compaction work from the caller's request context so an HTTP
	// client disconnect (qwegine proxy read timeout) can never abort or silently discard
	// the commit; the result still reaches the UI via the compaction.completed SSE event
	// and session hydration. The work is still cancelled on Shutdown via shutdownCh.
	workCtx, cancelWork := context.WithCancel(context.Background())
	watchDone := make(chan struct{})
	go func() {
		select {
		case <-m.shutdownCh:
			cancelWork()
		case <-watchDone:
		}
	}()
	comp, isNoop, cErr := m.compactSession(workCtx, sess, keepTailCount, "manual", budget)
	close(watchDone)
	cancelWork()
	return comp, isNoop, cErr
}

// ActiveRunCount returns the number of sessions currently executing turns.
func (m *Manager) ActiveRunCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.activeRuns)
}

// PendingApprovalCount returns the number of active approval gates awaiting user input.
func (m *Manager) PendingApprovalCount() int {
	return m.broker.PendingCount()
}

// Subscribe attaches an SSE subscriber to sessionID's EventHub ring.
func (m *Manager) Subscribe(ctx context.Context, sessionID string, afterSeq *uint64) (<-chan Event, uint64, bool, func()) {
	return m.hub.Subscribe(ctx, sessionID, afterSeq)
}

// SnapshotSeq returns the current head sequence number for sessionID.
func (m *Manager) SnapshotSeq(sessionID string) uint64 {
	return m.hub.SnapshotSeq(sessionID)
}

// SubscribeGlobal attaches an SSE subscriber to the daemon-wide EventHub ring.
func (m *Manager) SubscribeGlobal(ctx context.Context, afterSeq *uint64) (<-chan Event, uint64, bool, func()) {
	return m.hub.SubscribeGlobal(ctx, afterSeq)
}

// GlobalSnapshotSeq returns the latest head sequence number for the daemon-wide EventHub ring.
func (m *Manager) GlobalSnapshotSeq() uint64 {
	return m.hub.GlobalSnapshotSeq()
}

func (m *Manager) getLatchedEffort(sessionID, modelID, compID, configured string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.latchedEfforts[sessionID]
	if !ok {
		return ""
	}
	if entry.modelID != modelID || entry.compactionID != compID || entry.configuredEffort != configured {
		return ""
	}
	return entry.resolvedEffort
}

func (m *Manager) setLatchedEffort(sessionID, modelID, compID, configured, resolved string) {
	if resolved == "" {
		return
	}
	m.mu.Lock()
	m.latchedEfforts[sessionID] = latchedEffortEntry{
		modelID:          modelID,
		compactionID:     compID,
		configuredEffort: configured,
		resolvedEffort:   resolved,
	}
	m.mu.Unlock()
}

func (m *Manager) clearLatchedEffort(sessionID string) {
	m.mu.Lock()
	delete(m.latchedEfforts, sessionID)
	m.mu.Unlock()
}

// DropSession removes in-memory ring, idempotency caches, background processes, and isolated worktrees for a deleted session.
func (m *Manager) DropSession(sessionID string) {
	m.mu.Lock()
	delete(m.skillSessions, sessionID)
	delete(m.instructionSessions, sessionID)
	delete(m.latchedEfforts, sessionID)
	delete(m.sessionSecretGrants, sessionID)
	m.mu.Unlock()
	m.sBroker.CancelSession(sessionID)
	m.hub.DropSession(sessionID)
	m.idem.dropSession(sessionID)
	m.dropQueue(sessionID)
	if m.processes != nil {
		m.processes.KillSession(sessionID)
	}
	_ = sandbox.RemoveSessionWorktrees(sessionID)
}

// Shutdown cancels all running turns and waits for goroutines to finish or ctx to expire.
func (m *Manager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	m.closed = true
	for id, run := range m.activeRuns {
		run.stopReason.CompareAndSwap(nil, "shutdown")
		run.cancel()
		m.broker.CancelSession(id)
		m.qBroker.CancelSession(id)
		m.sBroker.CancelSession(id)
		m.subagents.CancelParent(id)
	}
	m.mu.Unlock()
	m.subagents.CancelAll()
	m.shutdownOnce.Do(func() { close(m.shutdownCh) })

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		if m.processes != nil {
			return m.processes.Close(ctx)
		}
		return nil
	case <-ctx.Done():
		if m.processes != nil {
			_ = m.processes.Close(ctx)
		}
		return ctx.Err()
	}
}
