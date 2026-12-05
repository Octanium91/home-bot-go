-- +goose Up
-- +goose StatementBegin

-- The evening digest (internal/scheduler/digest.go): what tomorrow brings,
-- each person's own like the morning one: on or off, the hour (local, of
-- the home) and the parts (domain.EveningParts): tomorrow's weather, plans
-- and the shopping list; a tip, the holidays, the events of the city and a
-- fact or a joke written by the assistant's model are off until chosen.
ALTER TABLE users
    ADD COLUMN evening_enabled BOOLEAN  NOT NULL DEFAULT FALSE,
    ADD COLUMN evening_hour    SMALLINT NOT NULL DEFAULT 21 CHECK (evening_hour BETWEEN 0 AND 23),
    ADD COLUMN evening_parts   TEXT[]   NOT NULL DEFAULT '{weather,plans,shopping}';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE users DROP COLUMN evening_enabled, DROP COLUMN evening_hour, DROP COLUMN evening_parts;
-- +goose StatementEnd
