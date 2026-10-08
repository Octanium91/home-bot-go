-- +goose Up
-- +goose StatementBegin

-- A card that waits for its check is brought back to the person once a day
-- for a few days: when it was last, and how many times.
ALTER TABLE photos
    ADD COLUMN nudged_at TIMESTAMPTZ,
    ADD COLUMN nudges INTEGER NOT NULL DEFAULT 0;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE photos DROP COLUMN nudged_at, DROP COLUMN nudges;
-- +goose StatementEnd
