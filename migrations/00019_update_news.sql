-- +goose Up
-- +goose StatementBegin

-- Whether the person is told what a new build of the bot brought, after an
-- update (internal/telegram/changes.go): told until they turn it off.
ALTER TABLE users ADD COLUMN news_off BOOLEAN NOT NULL DEFAULT FALSE;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE users DROP COLUMN news_off;
-- +goose StatementEnd
