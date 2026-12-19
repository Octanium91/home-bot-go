package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// AssistantLog implements domain.AssistantLogRepository on the
// assistant_requests and assistant_steps tables.
type AssistantLog struct {
	pool *pgxpool.Pool
}

const (
	sqlAssistantRequestInsert = `
INSERT INTO assistant_requests (user_id, actor_id, role, language, asked_at, question, answer, status, error,
                                provider, model, prompt_version, rounds, retries, prompt_tokens, output_tokens, duration_ms)
VALUES ($1, NULLIF($2, 0), $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
RETURNING id`

	sqlAssistantStepInsert = `
INSERT INTO assistant_steps (request_id, n, round, tool, args, result, rows, truncated, error, duration_ms)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`

	sqlAssistantFeedback = `
UPDATE assistant_requests SET feedback = $3, feedback_at = $4
 WHERE user_id = $1 AND id = $2`

	sqlAssistantStats = `
SELECT status, count(*)::int, count(*) FILTER (WHERE feedback = 1)::int, count(*) FILTER (WHERE feedback = -1)::int,
       COALESCE(sum(duration_ms), 0)::bigint, COALESCE(sum(prompt_tokens + output_tokens), 0)::bigint
  FROM assistant_requests
 WHERE user_id = $1 AND asked_at >= $2
 GROUP BY status`

	sqlAssistantList = `
SELECT id, user_id, COALESCE(actor_id, 0), role, language, asked_at, question, answer, status, error,
       provider, model, prompt_version, rounds, retries, prompt_tokens, output_tokens, duration_ms, feedback
  FROM assistant_requests
 WHERE user_id = $1 AND asked_at >= $2 AND asked_at < $3
 ORDER BY asked_at, id`

	sqlAssistantRecent = `
SELECT id, asked_at, question, answer, status
  FROM (SELECT id, asked_at, question, answer, status
          FROM assistant_requests
         WHERE user_id = $1 AND actor_id = $2 AND asked_at >= $3 AND status IN ('ok', 'no_data') AND answer <> ''
           AND prompt_version > 0
         ORDER BY asked_at DESC, id DESC
         LIMIT $4) t
 ORDER BY asked_at, id`

	sqlAssistantSteps = `
SELECT s.request_id, s.n, s.round, s.tool, s.args, s.result, s.rows, s.truncated, s.error, s.duration_ms
  FROM assistant_steps s
  JOIN assistant_requests r ON r.id = s.request_id
 WHERE r.user_id = $1 AND r.asked_at >= $2 AND r.asked_at < $3
 ORDER BY s.request_id, s.n`
)

// Add implements domain.AssistantLogRepository: the question and its steps
// in one transaction.
func (r *AssistantLog) Add(ctx context.Context, q *domain.AssistantRequest) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return wrapErr("log an assistant question", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	err = tx.QueryRow(ctx, sqlAssistantRequestInsert, q.UserID, q.ActorID, string(q.Role), string(q.Language), q.AskedAt,
		q.Question, q.Answer, q.Status, q.Error, q.Provider, q.Model, q.PromptVersion, q.Rounds, q.Retries,
		q.PromptTokens, q.OutputTokens, q.Duration.Milliseconds()).Scan(&q.ID)
	if err != nil {
		return wrapErr("log an assistant question", err)
	}
	batch := &pgx.Batch{}
	for _, s := range q.Steps {
		args := s.Args
		if args == nil {
			args = map[string]any{}
		}
		batch.Queue(sqlAssistantStepInsert, q.ID, s.N, s.Round, s.Tool, args, s.Result, s.Rows, s.Truncated,
			s.Error, s.Duration.Milliseconds())
	}
	if batch.Len() > 0 {
		if err := tx.SendBatch(ctx, batch).Close(); err != nil {
			return wrapErr("log the steps of an assistant question", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return wrapErr("log an assistant question", err)
	}
	return nil
}

// SetFeedback implements domain.AssistantLogRepository.
func (r *AssistantLog) SetFeedback(ctx context.Context, homeID, id int64, feedback int, at time.Time) error {
	if feedback < -1 || feedback > 1 {
		return domain.ErrValidation
	}
	var when *time.Time
	if feedback != 0 {
		when = &at
	}
	return execAffecting(ctx, r.pool, "mark an assistant answer", sqlAssistantFeedback, homeID, id, feedback, when)
}

// Stats implements domain.AssistantLogRepository.
func (r *AssistantLog) Stats(ctx context.Context, homeID int64, since time.Time) (*domain.AssistantStats, error) {
	rows, err := r.pool.Query(ctx, sqlAssistantStats, homeID, since)
	if err != nil {
		return nil, wrapErr("sum up the assistant log", err)
	}
	defer rows.Close()
	st := &domain.AssistantStats{ByStatus: map[string]int{}}
	var ms, tokens int64
	for rows.Next() {
		var (
			status        string
			n, up, down   int
			msSum, tokSum int64
		)
		if err := rows.Scan(&status, &n, &up, &down, &msSum, &tokSum); err != nil {
			return nil, wrapErr("sum up the assistant log", err)
		}
		st.ByStatus[status] = n
		st.Questions += n
		st.Up += up
		st.Down += down
		ms += msSum
		tokens += tokSum
	}
	if err := rows.Err(); err != nil {
		return nil, wrapErr("sum up the assistant log", err)
	}
	if st.Questions > 0 {
		st.AvgDuration = time.Duration(ms/int64(st.Questions)) * time.Millisecond
		st.AvgTokens = int(tokens / int64(st.Questions))
	}
	return st, nil
}

// List implements domain.AssistantLogRepository.
func (r *AssistantLog) List(ctx context.Context, homeID int64, from, to time.Time) ([]*domain.AssistantRequest, error) {
	scan := func(row rowScanner) (*domain.AssistantRequest, error) {
		var (
			q          domain.AssistantRequest
			role, lang string
			ms         int64
		)
		err := row.Scan(&q.ID, &q.UserID, &q.ActorID, &role, &lang, &q.AskedAt, &q.Question, &q.Answer, &q.Status, &q.Error,
			&q.Provider, &q.Model, &q.PromptVersion, &q.Rounds, &q.Retries, &q.PromptTokens, &q.OutputTokens, &ms, &q.Feedback)
		if err != nil {
			return nil, err
		}
		q.Role, q.Language, q.Duration = domain.Role(role), domain.Language(lang), time.Duration(ms)*time.Millisecond
		return &q, nil
	}
	list, err := queryAll(ctx, r.pool, "list the assistant log", scan, sqlAssistantList, homeID, from, to)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]*domain.AssistantRequest, len(list))
	for _, q := range list {
		byID[q.ID] = q
	}
	type stepRow struct {
		id int64
		s  domain.AssistantStep
	}
	scanStep := func(row rowScanner) (stepRow, error) {
		var (
			sr stepRow
			ms int64
		)
		err := row.Scan(&sr.id, &sr.s.N, &sr.s.Round, &sr.s.Tool, &sr.s.Args, &sr.s.Result, &sr.s.Rows, &sr.s.Truncated,
			&sr.s.Error, &ms)
		sr.s.Duration = time.Duration(ms) * time.Millisecond
		return sr, err
	}
	steps, err := queryAll(ctx, r.pool, "list the assistant steps", scanStep, sqlAssistantSteps, homeID, from, to)
	if err != nil {
		return nil, err
	}
	for _, sr := range steps {
		if q := byID[sr.id]; q != nil {
			q.Steps = append(q.Steps, sr.s)
		}
	}
	return list, nil
}

// Recent implements domain.AssistantLogRepository.
func (r *AssistantLog) Recent(ctx context.Context, homeID, actorID int64, since time.Time, limit int) ([]*domain.AssistantRequest, error) {
	if limit <= 0 || actorID == 0 {
		return nil, nil
	}
	scan := func(row rowScanner) (*domain.AssistantRequest, error) {
		q := domain.AssistantRequest{UserID: homeID, ActorID: actorID}
		err := row.Scan(&q.ID, &q.AskedAt, &q.Question, &q.Answer, &q.Status)
		return &q, err
	}
	return queryAll(ctx, r.pool, "read the recent assistant questions", scan, sqlAssistantRecent, homeID, actorID, since, limit)
}
