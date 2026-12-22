package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/policy"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
	"github.com/qwegnai/qwegn-agent/internal/vault"
)

const (
	defaultSecretRequestTTL = 120 * time.Second
	// ErrCodeSubagentNoUserPresent reports request_secret invoked inside a subagent.
	ErrCodeSubagentNoUserPresent = "SUBAGENT_NO_USER_PRESENT"
	// ErrCodeUnattendedNoUserPresent reports request_secret invoked inside an unattended automation.
	ErrCodeUnattendedNoUserPresent = "UNATTENDED_NO_USER_PRESENT"
	// ErrCodeSecretRequestExpired reports an expired blind secret entry request.
	ErrCodeSecretRequestExpired = "SECRET_REQUEST_EXPIRED"
)

var (
	// ErrSecretRequestExpired reports a secret_request that expired before user action.
	ErrSecretRequestExpired = errors.New("loop: secret request expired")
	// ErrSecretRequestAlreadyResolved reports a secret_request that was already resolved or cancelled.
	ErrSecretRequestAlreadyResolved = errors.New("loop: secret request already resolved")
	// ErrInvalidSecretResolution reports an invalid action on POST .../secret-requests/{reqId}.
	ErrInvalidSecretResolution = errors.New("loop: invalid secret request resolution action")
)

type secretRequestStore interface {
	CreateSecretRequest(ctx context.Context, req store.SecretRequest) (store.SecretRequest, error)
	GetSecretRequest(ctx context.Context, id string) (store.SecretRequest, error)
	ResolveSecretRequest(ctx context.Context, sessionID, id string, next store.SecretRequestStatus) (store.SecretRequest, error)
	ListPendingSecretRequests(ctx context.Context, sessionID string) ([]store.SecretRequest, error)
}

// SecretRequestResolution carries the human decision for a pending blind secret request.
type SecretRequestResolution struct {
	Action     string `json:"action"` // "grant_once" | "grant_session" | "deny"
	SecretName string `json:"secret_name,omitempty"`
	SecretID   string `json:"secret_id,omitempty"`
}

// SecretRequestDTO is the sanitized wire representation of a blind secret entry card.
type SecretRequestDTO struct {
	ID           string `json:"id"`
	SessionID    string `json:"session_id"`
	ToolRunID    string `json:"tool_run_id"`
	SecretName   string `json:"secret_name"`
	ExposureMode string `json:"exposure_mode"`
	TargetHint   string `json:"target_hint,omitempty"`
	Reason       string `json:"reason,omitempty"`
	Status       string `json:"status"`
	CreatedAt    string `json:"created_at"`
	ExpiresAt    string `json:"expires_at"`
	ResolvedAt   string `json:"resolved_at,omitempty"`
}

// ToSecretRequestDTO converts a persisted SecretRequest into its sanitized API/SSE form.
func ToSecretRequestDTO(r store.SecretRequest) SecretRequestDTO {
	dto := SecretRequestDTO{
		ID:           r.ID,
		SessionID:    r.SessionID,
		ToolRunID:    r.ToolRunID,
		SecretName:   r.SecretName,
		ExposureMode: r.ExposureMode,
		TargetHint:   vault.SanitizeApprovalDisplay(r.TargetHint),
		Reason:       vault.SanitizeApprovalDisplay(r.Reason),
		Status:       string(r.Status),
		CreatedAt:    FormatTime(r.CreatedAt),
		ExpiresAt:    FormatTime(r.ExpiresAt),
	}
	if r.ResolvedAt != nil {
		dto.ResolvedAt = FormatTime(*r.ResolvedAt)
	}
	return dto
}

// WithSecretRequestTTL overrides the 120s timeout for blind secret requests (primarily for tests).
func WithSecretRequestTTL(d time.Duration) Option {
	return func(m *Manager) error {
		if d <= 0 {
			return errors.New("loop: secret request TTL must be positive")
		}
		m.secretReqTTLOverride = d
		return nil
	}
}

type secretReqOutcome struct {
	status     store.SecretRequestStatus
	cancelled  bool
	secretName string
	secretID   string
	resolvedAt time.Time
}

type pendingSecretReqEntry struct {
	sessionID string
	ch        chan secretReqOutcome
	timer     *time.Timer
	done      bool
}

type secretRequestBroker struct {
	mu      sync.Mutex
	pending map[string]*pendingSecretReqEntry
}

func newSecretRequestBroker() *secretRequestBroker {
	return &secretRequestBroker{
		pending: make(map[string]*pendingSecretReqEntry),
	}
}

func (b *secretRequestBroker) Register(reqID, sessionID string, ttl time.Duration) (<-chan secretReqOutcome, error) {
	if reqID == "" {
		return nil, errors.New("loop: secret request ID must not be empty")
	}
	if ttl <= 0 {
		ttl = defaultSecretRequestTTL
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, dup := b.pending[reqID]; dup {
		return nil, fmt.Errorf("loop: duplicate pending secret request %s", reqID)
	}
	entry := &pendingSecretReqEntry{
		sessionID: sessionID,
		ch:        make(chan secretReqOutcome, 1),
	}
	entry.timer = time.AfterFunc(ttl, func() {
		b.expire(reqID)
	})
	b.pending[reqID] = entry
	return entry.ch, nil
}

func (b *secretRequestBroker) Resolve(sessionID, reqID string, out secretReqOutcome) error {
	b.mu.Lock()
	entry, ok := b.pending[reqID]
	if !ok || entry.done || entry.sessionID != sessionID {
		b.mu.Unlock()
		return store.ErrNotFound
	}
	entry.done = true
	delete(b.pending, reqID)
	entry.timer.Stop()
	b.mu.Unlock()

	entry.ch <- out
	close(entry.ch)
	return nil
}

func (b *secretRequestBroker) CancelSession(sessionID string) {
	now := time.Now().UTC()
	b.mu.Lock()
	var canceled []*pendingSecretReqEntry
	for id, entry := range b.pending {
		if entry.sessionID != sessionID || entry.done {
			continue
		}
		entry.done = true
		entry.timer.Stop()
		delete(b.pending, id)
		canceled = append(canceled, entry)
	}
	b.mu.Unlock()

	for _, entry := range canceled {
		entry.ch <- secretReqOutcome{status: store.SecretRequestExpired, cancelled: true, resolvedAt: now}
		close(entry.ch)
	}
}

func (b *secretRequestBroker) expire(reqID string) {
	now := time.Now().UTC()
	b.mu.Lock()
	entry, ok := b.pending[reqID]
	if !ok || entry.done {
		b.mu.Unlock()
		return
	}
	entry.done = true
	delete(b.pending, reqID)
	b.mu.Unlock()

	entry.ch <- secretReqOutcome{status: store.SecretRequestExpired, resolvedAt: now}
	close(entry.ch)
}

func (m *Manager) resolveSecretRequestTTL() time.Duration {
	if m.secretReqTTLOverride > 0 {
		return m.secretReqTTLOverride
	}
	return defaultSecretRequestTTL
}

// GrantSessionSecret records an in-RAM session grant so a freshly created session-only secret can be used immediately.
func (m *Manager) GrantSessionSecret(sessionID, name string) {
	m.grantSessionSecret(sessionID, name)
}

func (m *Manager) grantSessionSecret(sessionID, name string) {
	name = strings.TrimSpace(name)
	if sessionID == "" || name == "" {
		return
	}
	m.mu.Lock()
	if m.sessionSecretGrants == nil {
		m.sessionSecretGrants = make(map[string]map[string]struct{})
	}
	if m.sessionSecretGrants[sessionID] == nil {
		m.sessionSecretGrants[sessionID] = make(map[string]struct{})
	}
	m.sessionSecretGrants[sessionID][name] = struct{}{}
	m.mu.Unlock()
}

func (m *Manager) snapshotSessionSecretGrants(sessionID string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	set := m.sessionSecretGrants[sessionID]
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func (m *Manager) snapshotSecretsMeta(ctx context.Context, rootSessionID string) map[string]policy.SecretMeta {
	if m.vault == nil {
		return nil
	}
	items, err := m.vault.ListMetadataForSession(ctx, rootSessionID)
	if err != nil || len(items) == 0 {
		return nil
	}
	out := make(map[string]policy.SecretMeta, len(items))
	for _, it := range items {
		out[it.Name] = policy.SecretMeta{
			Name:         it.Name,
			ExposureMode: string(it.ExposureMode),
			Scope:        it.Scope,
			SessionID:    it.SessionID,
			AllowedHosts: slices.Clone(it.AllowedHosts),
			AllowedBins:  slices.Clone(it.AllowedBins),
		}
	}
	return out
}

func (m *Manager) awaitSecretRequest(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	toolRun store.ToolRun,
	maxSteps, budget int,
	req tools.SecretRequestPayload,
) (tools.SecretRequestResult, error) {
	if run != nil && run.unattended {
		return tools.SecretRequestResult{}, fmt.Errorf("%s: request_secret is unavailable inside unattended automation runs", ErrCodeUnattendedNoUserPresent)
	}
	if run != nil && run.subagentDepth > 0 {
		return tools.SecretRequestResult{}, fmt.Errorf("%s: request_secret is unavailable inside subagents", ErrCodeSubagentNoUserPresent)
	}
	srStore, ok := m.store.(secretRequestStore)
	if !ok {
		return tools.SecretRequestResult{}, errors.New("loop: secret request store unavailable")
	}

	mode := strings.TrimSpace(req.ExposureMode)
	if mode == "" {
		mode = string(vault.ExposureHTTP)
	}
	targetHint := buildSecretTargetHint(req)
	now := m.nowFn().UTC()
	ttl := m.resolveSecretRequestTTL()
	saved, err := srStore.CreateSecretRequest(ctx, store.SecretRequest{
		SessionID:    sess.ID,
		ToolRunID:    toolRun.ID,
		SecretName:   strings.TrimSpace(req.Name),
		ExposureMode: mode,
		TargetHint:   vault.SanitizeApprovalDisplay(targetHint),
		Reason:       vault.SanitizeApprovalDisplay(strings.TrimSpace(req.Reason)),
		Status:       store.SecretRequestPending,
		CreatedAt:    now,
		ExpiresAt:    now.Add(ttl),
	})
	if err != nil {
		return tools.SecretRequestResult{}, err
	}

	waitCh, err := m.sBroker.Register(saved.ID, sess.ID, ttl)
	if err != nil {
		return tools.SecretRequestResult{}, err
	}

	_ = m.store.UpdateSessionStatus(ctx, sess.ID, store.SessionAwaitingApproval, store.PauseReasonNone, nil)
	m.emitSessionStatus(sess.ID, store.SessionAwaitingApproval, store.PauseReasonNone, run.step, maxSteps, sess.LastPromptTokens, budget)

	payload, _ := json.Marshal(map[string]any{
		"turn_id":        run.turnID,
		"secret_request": ToSecretRequestDTO(saved),
	})
	m.hub.Publish(sess.ID, Event{
		TurnID:    run.turnID,
		Type:      "tool.secret_request",
		Payload:   payload,
		Timestamp: now,
	})

	return m.waitForSecretRequestOutcome(ctx, run, sess, srStore, saved, maxSteps, budget, waitCh)
}

func buildSecretTargetHint(req tools.SecretRequestPayload) string {
	switch req.ExposureMode {
	case string(vault.ExposurePipeFD), string(vault.ExposureEnv):
		return strings.Join(req.AllowedBins, ", ")
	default:
		return strings.Join(req.AllowedHosts, ", ")
	}
}

func (m *Manager) waitForSecretRequestOutcome(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	srStore secretRequestStore,
	saved store.SecretRequest,
	maxSteps, budget int,
	waitCh <-chan secretReqOutcome,
) (tools.SecretRequestResult, error) {
	select {
	case out := <-waitCh:
		if ctx.Err() != nil || out.cancelled {
			if resolved, rErr := srStore.ResolveSecretRequest(context.Background(), sess.ID, saved.ID, store.SecretRequestExpired); rErr == nil {
				m.publishSecretRequestResolved(resolved, run.turnID)
			}
			return tools.SecretRequestResult{}, errors.New("request_secret cancelled because turn stopped")
		}
		m.resumeAfterSecretRequest(ctx, run, sess, maxSteps, budget)
		switch out.status {
		case store.SecretRequestGrantedOnce, store.SecretRequestGrantedSession:
			secName := out.secretName
			if secName == "" {
				secName = saved.SecretName
			}
			return tools.SecretRequestResult{
				Status:     string(out.status),
				SecretName: secName,
				SecretID:   out.secretID,
			}, nil
		case store.SecretRequestDenied:
			return tools.SecretRequestResult{Status: string(store.SecretRequestDenied), SecretName: saved.SecretName}, nil
		default:
			if resolved, rErr := srStore.ResolveSecretRequest(context.Background(), sess.ID, saved.ID, store.SecretRequestExpired); rErr == nil {
				m.publishSecretRequestResolved(resolved, run.turnID)
			}
			return tools.SecretRequestResult{}, fmt.Errorf("%s: %w", ErrCodeSecretRequestExpired, ErrSecretRequestExpired)
		}
	case <-ctx.Done():
		m.sBroker.CancelSession(sess.ID)
		if resolved, rErr := srStore.ResolveSecretRequest(context.Background(), sess.ID, saved.ID, store.SecretRequestExpired); rErr == nil {
			m.publishSecretRequestResolved(resolved, run.turnID)
		}
		return tools.SecretRequestResult{}, errors.New("request_secret cancelled because turn stopped")
	}
}

func (m *Manager) resumeAfterSecretRequest(ctx context.Context, run *activeRun, sess store.Session, maxSteps, budget int) {
	_ = m.store.UpdateSessionStatus(ctx, sess.ID, store.SessionRunning, store.PauseReasonNone, nil)
	lastPrompt := sess.LastPromptTokens
	if refreshed, err := m.store.GetSession(ctx, sess.ID); err == nil {
		lastPrompt = refreshed.LastPromptTokens
	}
	m.emitSessionStatus(sess.ID, store.SessionRunning, store.PauseReasonNone, run.step, maxSteps, lastPrompt, budget)
}

// ResolveSecretRequest resolves a pending blind secret request belonging strictly to sessionID.
func (m *Manager) ResolveSecretRequest(ctx context.Context, sessionID, reqID string, res SecretRequestResolution) (store.SecretRequest, error) {
	next, err := parseSecretRequestAction(res.Action)
	if err != nil {
		return store.SecretRequest{}, err
	}
	srStore, ok := m.store.(secretRequestStore)
	if !ok {
		return store.SecretRequest{}, errors.New("loop: secret request store unavailable")
	}
	updated, err := srStore.ResolveSecretRequest(ctx, sessionID, reqID, next)
	if err != nil {
		if errors.Is(err, store.ErrSecretRequestExpired) {
			return store.SecretRequest{}, ErrSecretRequestExpired
		}
		if errors.Is(err, store.ErrSecretRequestAlreadyResolved) {
			return store.SecretRequest{}, ErrSecretRequestAlreadyResolved
		}
		return store.SecretRequest{}, err
	}
	secName := updated.SecretName
	if strings.TrimSpace(res.SecretName) != "" {
		secName = strings.TrimSpace(res.SecretName)
	}
	if next == store.SecretRequestGrantedSession {
		m.grantSessionSecret(sessionID, secName)
	}
	_ = m.sBroker.Resolve(sessionID, reqID, secretReqOutcome{
		status:     next,
		secretName: secName,
		secretID:   strings.TrimSpace(res.SecretID),
		resolvedAt: m.nowFn().UTC(),
	})
	m.publishSecretRequestResolved(updated, "")
	return updated, nil
}

func parseSecretRequestAction(action string) (store.SecretRequestStatus, error) {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "grant_once":
		return store.SecretRequestGrantedOnce, nil
	case "grant_session":
		return store.SecretRequestGrantedSession, nil
	case "deny":
		return store.SecretRequestDenied, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidSecretResolution, action)
	}
}

func resolveRunVaultActor(run *activeRun, sessID string) (redactor *vault.SessionRedactor, actorKind, actorID string) {
	actorKind, actorID = "session", sessID
	if run == nil {
		return nil, actorKind, actorID
	}
	redactor = run.redactor
	if run.unattended {
		actorKind = "automation"
		if run.automationID != "" {
			actorID = run.automationID
		}
		return redactor, actorKind, actorID
	}
	if run.parentSessionID != "" {
		actorID = run.parentSessionID
	}
	return redactor, actorKind, actorID
}

func wrapRedactedOutputCallback(run *activeRun, redactor *vault.SessionRedactor, push func(string, []byte)) func(string, []byte) {
	return func(stream string, chunk []byte) {
		if len(chunk) > 0 && run != nil && run.onActivity != nil {
			run.onActivity()
		}
		if redactor != nil && len(chunk) > 0 {
			chunk = redactor.RedactBytes(chunk)
		}
		push(stream, chunk)
	}
}

func (m *Manager) publishSecretRequestResolved(r store.SecretRequest, turnID string) {
	payload, _ := json.Marshal(map[string]any{
		"turn_id":        turnID,
		"secret_request": ToSecretRequestDTO(r),
	})
	m.hub.Publish(r.SessionID, Event{
		TurnID:    turnID,
		Type:      "secret_request.resolved",
		Payload:   payload,
		Timestamp: m.nowFn().UTC(),
	})
}
