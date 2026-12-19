-- +goose Up
-- +goose StatementBegin

-- ---------------------------------------------------------------------------
-- ai_usage: what the models cost a home, one row per day (the home's local
-- date), person, feature, provider and model, added up as the requests go
-- (internal/aiusage). actor_id 0 is the home itself (digests, the scheduler);
-- it has no foreign key so a person who left stays in the home's sums.
-- searches counts the requests sent with Google Search on.
-- ---------------------------------------------------------------------------
CREATE TABLE ai_usage (
    user_id       BIGINT  NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    actor_id      BIGINT  NOT NULL DEFAULT 0,
    day           DATE    NOT NULL,
    feature       TEXT    NOT NULL CHECK (feature IN ('assistant', 'digest', 'ocr', 'voice', 'learning')),
    provider      TEXT    NOT NULL,
    model         TEXT    NOT NULL DEFAULT '',
    requests      INTEGER NOT NULL DEFAULT 0,
    failed        INTEGER NOT NULL DEFAULT 0,
    prompt_tokens BIGINT  NOT NULL DEFAULT 0,
    output_tokens BIGINT  NOT NULL DEFAULT 0,
    searches      INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (user_id, day, actor_id, feature, provider, model)
);

-- ---------------------------------------------------------------------------
-- ai_prices: the prices a home's owner set for a model, in US dollars, to
-- show what the usage costs (an estimate; the bot keeps no price list).
-- ---------------------------------------------------------------------------
CREATE TABLE ai_prices (
    user_id    BIGINT        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    model      TEXT          NOT NULL,
    input      NUMERIC(10,4) NOT NULL CHECK (input >= 0),   -- per 1M prompt tokens
    output     NUMERIC(10,4) NOT NULL CHECK (output >= 0),  -- per 1M output tokens
    search     NUMERIC(10,4) NOT NULL DEFAULT 0 CHECK (search >= 0), -- per 1000 searches
    updated_at TIMESTAMPTZ   NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, model)
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS ai_prices;
DROP TABLE IF EXISTS ai_usage;
-- +goose StatementEnd
