-- +goose Up
-- +goose StatementBegin

-- The morning digest (internal/scheduler/digest.go): each person of the
-- home may switch it on for themselves and pick its hour (local, of the
-- home) and its parts (domain.DigestPart): the weather, yesterday's power,
-- now, what is due today; a tip for the day and a fact or a joke written by
-- the assistant's model are off until chosen. Off by default; the hour and
-- the parts are kept while it is off.
ALTER TABLE users
    ADD COLUMN digest_enabled BOOLEAN  NOT NULL DEFAULT FALSE,
    ADD COLUMN digest_hour    SMALLINT NOT NULL DEFAULT 10 CHECK (digest_hour BETWEEN 0 AND 23),
    ADD COLUMN digest_parts   TEXT[]   NOT NULL DEFAULT '{weather,yesterday,now,today}';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE users DROP COLUMN digest_enabled, DROP COLUMN digest_hour, DROP COLUMN digest_parts;
-- +goose StatementEnd
