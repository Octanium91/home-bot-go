-- +goose Up
-- +goose StatementBegin

-- The log of the assistant (internal/assistant): every question of the
-- people of a home with its answer and everything it took, to study how the
-- answers go and to tune the prompt and the tools (the replay, the export).
-- Kept as long as the home's journal (home_settings.history_months).
CREATE TABLE assistant_requests (
    id             BIGSERIAL   PRIMARY KEY,
    -- The home (its superuser) and who asked.
    user_id        BIGINT      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    actor_id       BIGINT      REFERENCES users (id) ON DELETE SET NULL,
    role           TEXT        NOT NULL,
    -- The language of the answer.
    language       TEXT        NOT NULL,
    asked_at       TIMESTAMPTZ NOT NULL,
    question       TEXT        NOT NULL,
    answer         TEXT        NOT NULL DEFAULT '',
    -- ok, no_data, no_answer, timeout, error (assistant.Status).
    status         TEXT        NOT NULL,
    error          TEXT        NOT NULL DEFAULT '',
    provider       TEXT        NOT NULL,
    model          TEXT        NOT NULL,
    prompt_version INTEGER     NOT NULL,
    rounds         INTEGER     NOT NULL,
    -- Requests to the model sent again (a quota, a busy model).
    retries        INTEGER     NOT NULL DEFAULT 0,
    prompt_tokens  INTEGER     NOT NULL,
    output_tokens  INTEGER     NOT NULL,
    duration_ms    INTEGER     NOT NULL,
    -- 1 👍, -1 👎, 0 none.
    feedback       SMALLINT    NOT NULL DEFAULT 0 CHECK (feedback BETWEEN -1 AND 1),
    feedback_at    TIMESTAMPTZ
);

CREATE INDEX assistant_requests_home ON assistant_requests (user_id, asked_at);

-- The tool calls of a question, in order, with what they returned.
CREATE TABLE assistant_steps (
    request_id  BIGINT  NOT NULL REFERENCES assistant_requests (id) ON DELETE CASCADE,
    n           INTEGER NOT NULL,
    round       INTEGER NOT NULL,
    tool        TEXT    NOT NULL,
    args        JSONB   NOT NULL DEFAULT '{}',
    result      TEXT    NOT NULL,
    rows        INTEGER NOT NULL,
    truncated   BOOLEAN NOT NULL,
    error       TEXT    NOT NULL DEFAULT '',
    duration_ms INTEGER NOT NULL,
    PRIMARY KEY (request_id, n)
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE assistant_steps;
DROP TABLE assistant_requests;
-- +goose StatementEnd
