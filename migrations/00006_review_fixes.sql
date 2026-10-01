-- +goose Up
-- +goose StatementBegin

-- photos: a download that fails for want of Telegram is retried later
-- (retry_at) and given up after a few attempts; a card that could not reach
-- the user is sent again (card_pending); a receipt waits on its own card with
-- what was read from it (receipt). The photos of an album (one message)
-- share group_id; when they are read as one receipt the others point at the
-- photo whose card carries it (lead_id) and go with it.
ALTER TABLE photos
    ADD COLUMN attempts     INTEGER     NOT NULL DEFAULT 0,
    ADD COLUMN retry_at     TIMESTAMPTZ,
    ADD COLUMN card_pending BOOLEAN     NOT NULL DEFAULT FALSE,
    ADD COLUMN receipt      JSONB,
    ADD COLUMN group_id     TEXT        NOT NULL DEFAULT '',
    ADD COLUMN lead_id      BIGINT      REFERENCES photos (id) ON DELETE CASCADE;
CREATE INDEX photos_card_pending_idx ON photos (id) WHERE card_pending;
CREATE INDEX photos_group_idx ON photos (user_id, group_id) WHERE group_id <> '';
CREATE INDEX photos_lead_idx ON photos (lead_id) WHERE lead_id IS NOT NULL;

-- When the rent was switched on and when the home got its meters (NULL:
-- since the user registered): months due before that are never overdue.
ALTER TABLE home_settings
    ADD COLUMN rent_since   TIMESTAMPTZ,
    ADD COLUMN meters_since TIMESTAMPTZ;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE home_settings
    DROP COLUMN rent_since,
    DROP COLUMN meters_since;
DROP INDEX photos_lead_idx;
DROP INDEX photos_group_idx;
DROP INDEX photos_card_pending_idx;
ALTER TABLE photos
    DROP COLUMN attempts,
    DROP COLUMN retry_at,
    DROP COLUMN card_pending,
    DROP COLUMN receipt,
    DROP COLUMN group_id,
    DROP COLUMN lead_id;
-- +goose StatementEnd
