-- +goose Up
-- +goose StatementBegin

-- The lists of a home (internal/service/items.go): plans and notes, a plan
-- with its day and maybe its time ("guests on 20.12 at 18:00"), and the
-- shopping list. An item is the home's (owner_id NULL, the default) or one
-- person's own (owner_id). Done items and past plans go with the journal
-- (history_months); bought ones a week after they were ticked.
CREATE TABLE home_items (
    id         BIGSERIAL   PRIMARY KEY,
    user_id    BIGINT      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    owner_id   BIGINT      REFERENCES users (id) ON DELETE CASCADE,
    kind       TEXT        NOT NULL CHECK (kind IN ('plan', 'shopping')),
    text       TEXT        NOT NULL CHECK (length(text) BETWEEN 1 AND 500),
    due_date   DATE,
    due_time   TIME,
    done       BOOLEAN     NOT NULL DEFAULT FALSE,
    done_at    TIMESTAMPTZ,
    created_by BIGINT      REFERENCES users (id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (due_time IS NULL OR due_date IS NOT NULL)
);

CREATE INDEX home_items_home ON home_items (user_id, kind, done);

-- The digest gets the plans of the day and the shopping list: a digest
-- that kept the default parts gets them too.
ALTER TABLE users ALTER COLUMN digest_parts SET DEFAULT '{weather,plans,shopping,yesterday,now,today}';
UPDATE users SET digest_parts = '{weather,plans,shopping,yesterday,now,today}'
 WHERE digest_parts = '{weather,yesterday,now,today}';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE users ALTER COLUMN digest_parts SET DEFAULT '{weather,yesterday,now,today}';
DROP TABLE home_items;
-- +goose StatementEnd
