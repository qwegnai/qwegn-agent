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

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
)

var (
	// ErrQuestionExpired reports an ask_user prompt that expired before receiving a reply.
	ErrQuestionExpired = errors.New("loop: question expired or not pending")
	// ErrQuestionAlreadyAnswered reports a question that was already answered or cancelled.
	ErrQuestionAlreadyAnswered = errors.New("loop: question already resolved")
	// ErrInvalidQuestionAnswer reports an empty or invalid reply to ask_user.
	ErrInvalidQuestionAnswer = errors.New("loop: invalid question answer")
)

type questionOutcome struct {
	answered       bool
	cancelled      bool
	answer         string
	selectedOption string
	resolvedAt     time.Time
}

type pendingQuestionEntry struct {
	sessionID string
	ch        chan questionOutcome
	timer     *time.Timer
	done      bool
}

type questionBroker struct {
	mu      sync.Mutex
	pending map[string]*pendingQuestionEntry
}

func newQuestionBroker() *questionBroker {
	return &questionBroker{
		pending: make(map[string]*pendingQuestionEntry),
	}
}

func (b *questionBroker) Register(questionID, sessionID string, ttl time.Duration) (<-chan questionOutcome, error) {
	if questionID == "" {
		return nil, errors.New("loop: questionID must not be empty")
	}
	if ttl <= 0 {
		ttl = 300 * time.Second
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, exists := b.pending[questionID]; exists {
		return nil, fmt.Errorf("loop: duplicate pending question %s", questionID)
	}
	entry := &pendingQuestionEntry{
		sessionID: sessionID,
		ch:        make(chan questionOutcome, 1),
	}
	entry.timer = time.AfterFunc(ttl, func() {
		b.expire(questionID)
	})
	b.pending[questionID] = entry
	return entry.ch, nil
}

func (b *questionBroker) Resolve(questionID string, out questionOutcome) error {
	b.mu.Lock()
	entry, ok := b.pending[questionID]
	if !ok || entry.done {
		b.mu.Unlock()
		return errors.New("loop: question not pending in broker")
	}
	entry.done = true
	delete(b.pending, questionID)
	entry.timer.Stop()
	b.mu.Unlock()

	entry.ch <- out
	close(entry.ch)
	return nil
}

func (b *questionBroker) CancelSession(sessionID string) {
	now := time.Now().UTC()
	b.mu.Lock()
	var canceled []*pendingQuestionEntry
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
		entry.ch <- questionOutcome{cancelled: true, resolvedAt: now}
		close(entry.ch)
	}
}

func (b *questionBroker) expire(questionID string) {
	now := time.Now().UTC()
	b.mu.Lock()
	entry, ok := b.pending[questionID]
	if !ok || entry.done {
		b.mu.Unlock()
		return
	}
	entry.done = true
	delete(b.pending, questionID)
	b.mu.Unlock()

	entry.ch <- questionOutcome{resolvedAt: now}
	close(entry.ch)
}

func (m *Manager) resolveQuestionTTL(settings config.Settings) time.Duration {
	if m.questionTTLOverride > 0 {
		return m.questionTTLOverride
	}
	sec := max(settings.Locked.ApprovalTTLSeconds, config.DefaultApprovalTTLSeconds)
	return time.Duration(sec) * time.Second
}

func (m *Manager) awaitUserQuestion(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	toolRun store.ToolRun,
	maxSteps, budget int,
	req tools.AskUserRequest,
) (tools.AskUserResponse, error) {
	if run != nil && run.unattended {
		return tools.AskUserResponse{}, errors.New("UNATTENDED_NO_USER_PRESENT: ask_user is unavailable inside unattended automation runs")
	}
	settings := m.settings.Get()
	ttl := m.resolveQuestionTTL(settings)
	now := m.nowFn().UTC()

	q, err := m.store.CreateUserQuestion(ctx, store.UserQuestion{
		SessionID:     sess.ID,
		ToolRunID:     toolRun.ID,
		Question:      req.Question,
		Options:       req.Options,
		AllowFreeform: req.AllowFreeform,
		Status:        store.QuestionPending,
		CreatedAt:     now,
		ExpiresAt:     now.Add(ttl),
	})
	if err != nil {
		return tools.AskUserResponse{}, err
	}

	waitCh, err := m.qBroker.Register(q.ID, sess.ID, ttl)
	if err != nil {
		return tools.AskUserResponse{}, err
	}

	_ = m.store.UpdateSessionStatus(ctx, sess.ID, store.SessionAwaitingApproval, store.PauseReasonNone, nil)
	m.emitSessionStatus(sess.ID, store.SessionAwaitingApproval, store.PauseReasonNone, run.step, maxSteps, sess.LastPromptTokens, budget)

	payload, _ := json.Marshal(map[string]any{
		"turn_id":  run.turnID,
		"question": ToQuestionDTO(q),
	})
	m.hub.Publish(sess.ID, Event{
		TurnID:    run.turnID,
		Type:      "question.requested",
		Payload:   payload,
		Timestamp: now,
	})

	return m.waitForQuestionOutcome(ctx, run, sess, q, maxSteps, budget, waitCh)
}

func (m *Manager) waitForQuestionOutcome(
	ctx context.Context,
	run *activeRun,
	sess store.Session,
	q store.UserQuestion,
	maxSteps, budget int,
	waitCh <-chan questionOutcome,
) (tools.AskUserResponse, error) {
	select {
	case out := <-waitCh:
		if ctx.Err() != nil || out.cancelled {
			cancelAt := m.nowFn().UTC()
			if resolved, rErr := m.store.ResolveUserQuestionStatus(context.Background(), q.ID, store.QuestionCancelled, cancelAt); rErr == nil {
				m.publishQuestionResolved(resolved, run.turnID)
			}
			return tools.AskUserResponse{}, errors.New("ask_user cancelled because turn stopped")
		}
		_ = m.store.UpdateSessionStatus(ctx, sess.ID, store.SessionRunning, store.PauseReasonNone, nil)
		lastPrompt := sess.LastPromptTokens
		if refreshed, err := m.store.GetSession(ctx, sess.ID); err == nil {
			lastPrompt = refreshed.LastPromptTokens
		}
		m.emitSessionStatus(sess.ID, store.SessionRunning, store.PauseReasonNone, run.step, maxSteps, lastPrompt, budget)

		if out.answered {
			return tools.AskUserResponse{
				Answer:         out.answer,
				SelectedOption: out.selectedOption,
			}, nil
		}

		expAt := out.resolvedAt
		if expAt.Before(q.ExpiresAt) {
			expAt = q.ExpiresAt
		}
		if resolved, rErr := m.store.ResolveUserQuestionStatus(context.Background(), q.ID, store.QuestionExpired, expAt); rErr == nil {
			m.publishQuestionResolved(resolved, run.turnID)
		}
		return tools.AskUserResponse{}, errors.New("ask_user timed out before receiving a user reply")

	case <-ctx.Done():
		cancelAt := m.nowFn().UTC()
		_ = m.qBroker.Resolve(q.ID, questionOutcome{cancelled: true, resolvedAt: cancelAt})
		if resolved, rErr := m.store.ResolveUserQuestionStatus(context.Background(), q.ID, store.QuestionCancelled, cancelAt); rErr == nil {
			m.publishQuestionResolved(resolved, run.turnID)
		}
		return tools.AskUserResponse{}, errors.New("ask_user cancelled because turn stopped")
	}
}

// AnswerQuestion validates a user reply, atomically records it in SQLite, wakes ask_user, and emits question.resolved.
func (m *Manager) AnswerQuestion(ctx context.Context, questionID, answer, selectedOption string) (store.UserQuestion, error) {
	q, err := m.store.GetUserQuestion(ctx, questionID)
	if err != nil {
		return store.UserQuestion{}, err
	}
	ans, sel, err := normalizeQuestionAnswer(q, answer, selectedOption)
	if err != nil {
		return store.UserQuestion{}, err
	}

	answeredAt := m.nowFn().UTC()
	resolved, err := m.store.AnswerUserQuestion(ctx, questionID, ans, sel, answeredAt)
	if err != nil {
		return store.UserQuestion{}, mapAnswerQuestionError(err)
	}

	_ = m.qBroker.Resolve(questionID, questionOutcome{
		answered:       true,
		answer:         ans,
		selectedOption: sel,
		resolvedAt:     answeredAt,
	})
	m.publishQuestionResolved(resolved, "")
	return resolved, nil
}

func normalizeQuestionAnswer(q store.UserQuestion, answer, selectedOption string) (ans, sel string, err error) {
	ans = strings.TrimSpace(answer)
	sel = strings.TrimSpace(selectedOption)
	if sel != "" && len(q.Options) > 0 && !slices.Contains(q.Options, sel) {
		return "", "", fmt.Errorf("%w: unknown selected_option %q", ErrInvalidQuestionAnswer, sel)
	}
	if !q.AllowFreeform && len(q.Options) > 0 && sel == "" {
		if !slices.Contains(q.Options, ans) {
			return "", "", fmt.Errorf("%w: please select one of the provided options", ErrInvalidQuestionAnswer)
		}
		sel = ans
	}
	if ans == "" && sel != "" {
		ans = sel
	}
	if ans == "" {
		return "", "", fmt.Errorf("%w: answer must not be empty", ErrInvalidQuestionAnswer)
	}
	return ans, sel, nil
}

func mapAnswerQuestionError(err error) error {
	switch {
	case errors.Is(err, store.ErrQuestionExpired):
		return fmt.Errorf("%w: %w", ErrQuestionExpired, err)
	case errors.Is(err, store.ErrQuestionAlreadyAnswered):
		return fmt.Errorf("%w: %w", ErrQuestionAlreadyAnswered, err)
	default:
		return err
	}
}

func (m *Manager) publishQuestionResolved(q store.UserQuestion, turnID string) {
	payloadMap := map[string]any{
		"question_id":     q.ID,
		"tool_run_id":     q.ToolRunID,
		"status":          string(q.Status),
		"answer":          q.AnswerText,
		"selected_option": q.SelectedOpt,
		"answered_at":     FormatTimePtr(q.AnsweredAt),
	}
	if turnID != "" {
		payloadMap["turn_id"] = turnID
	}
	payload, _ := json.Marshal(payloadMap)
	m.hub.Publish(q.SessionID, Event{
		TurnID:    turnID,
		Type:      "question.resolved",
		Payload:   payload,
		Timestamp: m.nowFn().UTC(),
	})
}
