package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const userQuestionSelectSQL = `
SELECT id, session_id, tool_run_id, question, options_json, allow_freeform,
       status, answer_text, selected_opt, created_at, answered_at, expires_at
FROM user_questions`

// CreateUserQuestion inserts a pending structured question bound to a tool_run.
func (s *Store) CreateUserQuestion(ctx context.Context, q UserQuestion) (UserQuestion, error) {
	if q.ID == "" {
		q.ID = NewID()
	}
	if q.Status == "" {
		q.Status = QuestionPending
	}
	if q.CreatedAt.IsZero() {
		q.CreatedAt = s.nowFn().UTC()
	}
	if q.Options == nil {
		q.Options = []string{}
	}
	optsBytes, err := json.Marshal(q.Options)
	if err != nil {
		return UserQuestion{}, fmt.Errorf("store: marshal question options: %w", err)
	}
	allowInt := 0
	if q.AllowFreeform {
		allowInt = 1
	}

	_, err = s.db.ExecContext(ctx, `
INSERT INTO user_questions (
  id, session_id, tool_run_id, question, options_json, allow_freeform,
  status, answer_text, selected_opt, created_at, answered_at, expires_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		q.ID, q.SessionID, q.ToolRunID, q.Question, string(optsBytes), allowInt,
		string(q.Status), q.AnswerText, q.SelectedOpt,
		q.CreatedAt.UTC().UnixMilli(), nullableTimeMS(q.AnsweredAt), q.ExpiresAt.UTC().UnixMilli(),
	)
	if err != nil {
		return UserQuestion{}, fmt.Errorf("store: insert user_question %s: %w", q.ID, err)
	}
	return q, nil
}

// GetUserQuestion returns one UserQuestion by id or ErrNotFound.
func (s *Store) GetUserQuestion(ctx context.Context, id string) (UserQuestion, error) {
	q, err := scanUserQuestion(s.db.QueryRowContext(ctx, userQuestionSelectSQL+" WHERE id = ?", id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return UserQuestion{}, ErrNotFound
		}
		return UserQuestion{}, fmt.Errorf("store: get user_question %s: %w", id, err)
	}
	return q, nil
}

// AnswerUserQuestion atomically transitions a pending question to answered inside BEGIN IMMEDIATE.
func (s *Store) AnswerUserQuestion(
	ctx context.Context,
	id, answerText, selectedOpt string,
	answeredAt time.Time,
) (UserQuestion, error) {
	if answeredAt.IsZero() {
		answeredAt = s.nowFn().UTC()
	}
	nowMS := answeredAt.UTC().UnixMilli()

	var selPtr *string
	if selectedOpt != "" {
		selPtr = &selectedOpt
	}

	var (
		answered    UserQuestion
		conflictErr error
	)
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		res, execErr := tx.ExecContext(ctx, `
UPDATE user_questions
SET status = 'answered', answer_text = ?, selected_opt = ?, answered_at = ?
WHERE id = ? AND status = 'pending' AND expires_at >= ?`,
			answerText, selPtr, nowMS, id, nowMS,
		)
		if execErr != nil {
			return fmt.Errorf("store: answer user_question %s: %w", id, execErr)
		}
		n, rowsErr := res.RowsAffected()
		if rowsErr != nil {
			return fmt.Errorf("store: answer user_question rows: %w", rowsErr)
		}
		if n == 0 {
			conflictErr = classifyQuestionConflictTx(ctx, tx, id, nowMS)
			// Return nil so any pending -> expired transition commits cleanly.
			return nil
		}
		loaded, scanErr := scanUserQuestion(tx.QueryRowContext(ctx, userQuestionSelectSQL+" WHERE id = ?", id))
		if scanErr != nil {
			return fmt.Errorf("store: load answered user_question %s: %w", id, scanErr)
		}
		answered = loaded
		return nil
	})
	if err != nil {
		return UserQuestion{}, err
	}
	if conflictErr != nil {
		return UserQuestion{}, conflictErr
	}
	return answered, nil
}

// ResolveUserQuestionStatus atomically transitions a pending question to cancelled or expired.
func (s *Store) ResolveUserQuestionStatus(
	ctx context.Context,
	id string,
	status QuestionStatus,
	resolvedAt time.Time,
) (UserQuestion, error) {
	if status != QuestionCancelled && status != QuestionExpired {
		return UserQuestion{}, fmt.Errorf("store: invalid terminal question status %q", status)
	}
	if resolvedAt.IsZero() {
		resolvedAt = s.nowFn().UTC()
	}
	nowMS := resolvedAt.UTC().UnixMilli()

	var (
		updated     UserQuestion
		conflictErr error
	)
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		res, execErr := tx.ExecContext(ctx, `
UPDATE user_questions
SET status = ?, answered_at = COALESCE(answered_at, ?)
WHERE id = ? AND status = 'pending'`, string(status), nowMS, id)
		if execErr != nil {
			return fmt.Errorf("store: resolve user_question status %s: %w", id, execErr)
		}
		n, rowsErr := res.RowsAffected()
		if rowsErr != nil {
			return fmt.Errorf("store: resolve user_question rows: %w", rowsErr)
		}
		if n == 0 {
			conflictErr = classifyQuestionConflictTx(ctx, tx, id, nowMS)
			return nil
		}
		loaded, scanErr := scanUserQuestion(tx.QueryRowContext(ctx, userQuestionSelectSQL+" WHERE id = ?", id))
		if scanErr != nil {
			return fmt.Errorf("store: load resolved user_question %s: %w", id, scanErr)
		}
		updated = loaded
		return nil
	})
	if err != nil {
		return UserQuestion{}, err
	}
	if conflictErr != nil {
		return UserQuestion{}, conflictErr
	}
	return updated, nil
}

// ListPendingUserQuestions returns pending questions for sessionID ordered by creation time.
func (s *Store) ListPendingUserQuestions(ctx context.Context, sessionID string) ([]UserQuestion, error) {
	rows, err := s.db.QueryContext(ctx,
		userQuestionSelectSQL+" WHERE session_id = ? AND status = 'pending' ORDER BY created_at ASC",
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list pending user_questions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]UserQuestion, 0)
	for rows.Next() {
		q, scanErr := scanUserQuestion(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("store: scan user_question: %w", scanErr)
		}
		out = append(out, q)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate user_questions: %w", err)
	}
	return out, nil
}

func classifyQuestionConflictTx(ctx context.Context, tx *sql.Tx, id string, nowMS int64) error {
	var currentStatus string
	var expiresMS int64
	err := tx.QueryRowContext(ctx,
		"SELECT status, expires_at FROM user_questions WHERE id = ?", id,
	).Scan(&currentStatus, &expiresMS)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("store: inspect user_question conflict %s: %w", id, err)
	}
	if currentStatus == string(QuestionExpired) {
		return ErrQuestionExpired
	}
	if currentStatus == string(QuestionPending) && nowMS >= expiresMS {
		_, _ = tx.ExecContext(ctx, `
UPDATE user_questions SET status = 'expired', answered_at = ? WHERE id = ? AND status = 'pending'`, nowMS, id)
		return ErrQuestionExpired
	}
	return ErrQuestionAlreadyAnswered
}

func scanUserQuestion(r rowScanner) (UserQuestion, error) {
	var (
		q             UserQuestion
		optsJSON      string
		allowFreeform int
		status        string
		answerText    sql.NullString
		selectedOpt   sql.NullString
		createdMS     int64
		answeredMS    sql.NullInt64
		expiresMS     int64
	)
	err := r.Scan(
		&q.ID, &q.SessionID, &q.ToolRunID, &q.Question, &optsJSON, &allowFreeform,
		&status, &answerText, &selectedOpt, &createdMS, &answeredMS, &expiresMS,
	)
	if err != nil {
		return UserQuestion{}, err
	}
	if optsJSON != "" {
		if uErr := json.Unmarshal([]byte(optsJSON), &q.Options); uErr != nil {
			return UserQuestion{}, fmt.Errorf("decode options_json: %w", uErr)
		}
	}
	if q.Options == nil {
		q.Options = []string{}
	}
	q.AllowFreeform = allowFreeform != 0
	q.Status = QuestionStatus(status)
	q.AnswerText = nullStringPtr(answerText)
	q.SelectedOpt = nullStringPtr(selectedOpt)
	q.CreatedAt = timeFromMS(createdMS)
	q.AnsweredAt = nullTimeFromMS(answeredMS)
	q.ExpiresAt = timeFromMS(expiresMS)
	return q, nil
}
