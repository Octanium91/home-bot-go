-- +goose Up
-- +goose StatementBegin

-- The style of a person's digests (internal/scheduler/lively.go), the same
-- for the morning one and the evening one: calm (the plain lines, as
-- before) or lively (a greeting that changes every day, a remark on the
-- weather, a wish at the end; the facts stay as they are).
ALTER TABLE users
    ADD COLUMN digest_style TEXT NOT NULL DEFAULT 'calm' CHECK (digest_style IN ('calm', 'lively'));

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE users DROP COLUMN digest_style;
-- +goose StatementEnd
