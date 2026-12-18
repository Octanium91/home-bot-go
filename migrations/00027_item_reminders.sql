-- +goose Up
-- +goose StatementBegin

-- A plan of the lists repeats and reminds (internal/service/items.go,
-- internal/scheduler/plans.go): notes are its steps, one per line;
-- repeat_days the weekdays it repeats on (bit 1 << weekday, Sunday 0; 0 for
-- once), from due_date to until_date (inclusive, none: for good); remind
-- sends a message at due_time on each of its days. last_done is the last
-- day it was done (no more reminders that day), snooze_until moves the
-- reminder of a day later, skip_from..skip_until pauses those days
-- (inclusive; no skip_from: from now on).
ALTER TABLE home_items
    ADD COLUMN notes        TEXT        NOT NULL DEFAULT '' CHECK (length(notes) <= 1000),
    ADD COLUMN repeat_days  SMALLINT    NOT NULL DEFAULT 0 CHECK (repeat_days BETWEEN 0 AND 127),
    ADD COLUMN until_date   DATE,
    ADD COLUMN remind       BOOLEAN     NOT NULL DEFAULT FALSE,
    ADD COLUMN last_done    DATE,
    ADD COLUMN snooze_until TIMESTAMPTZ,
    ADD COLUMN skip_from    DATE,
    ADD COLUMN skip_until   DATE,
    ADD CONSTRAINT home_items_repeat_dated CHECK (repeat_days = 0 OR due_date IS NOT NULL),
    ADD CONSTRAINT home_items_until CHECK (until_date IS NULL OR (repeat_days <> 0 AND until_date >= due_date)),
    ADD CONSTRAINT home_items_remind_time CHECK (NOT remind OR due_time IS NOT NULL);

CREATE INDEX home_items_reminding ON home_items (id) WHERE remind;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX home_items_reminding;
ALTER TABLE home_items
    DROP COLUMN notes, DROP COLUMN repeat_days, DROP COLUMN until_date, DROP COLUMN remind,
    DROP COLUMN last_done, DROP COLUMN snooze_until, DROP COLUMN skip_from, DROP COLUMN skip_until;
-- +goose StatementEnd
