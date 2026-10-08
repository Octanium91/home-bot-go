-- +goose Up
-- +goose StatementBegin

-- The secrets of the bot itself (the Telegram token), sealed with the key of
-- the bot (internal/secret), which is kept outside the database.
CREATE TABLE bot_secrets (
    name       TEXT PRIMARY KEY,
    value      TEXT        NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE bot_secrets;
-- +goose StatementEnd
