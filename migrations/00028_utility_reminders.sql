-- +goose Up
-- +goose StatementBegin

-- The utilities of a month are paid around a day of the next one
-- (internal/scheduler/decide.go, utilityStages): utilities_day (0: no
-- reminder, the default) is that day, and while the bill of the month is not
-- recorded the reminder comes again every utilities_repeat_days days, until
-- the month after.
ALTER TABLE home_settings
    ADD COLUMN utilities_day         SMALLINT NOT NULL DEFAULT 0 CHECK (utilities_day BETWEEN 0 AND 31),
    ADD COLUMN utilities_repeat_days SMALLINT NOT NULL DEFAULT 3 CHECK (utilities_repeat_days BETWEEN 1 AND 14);

-- The evening digest tells what is due tomorrow: a digest that kept the
-- default parts gets the part too, and so does a new one.
ALTER TABLE users ALTER COLUMN evening_parts SET DEFAULT '{weather,plans,shopping,today}';
UPDATE users SET evening_parts = array_append(evening_parts, 'today')
 WHERE NOT ('today' = ANY (evening_parts));

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE users ALTER COLUMN evening_parts SET DEFAULT '{weather,plans,shopping}';
UPDATE users SET evening_parts = array_remove(evening_parts, 'today');
ALTER TABLE home_settings DROP COLUMN utilities_day, DROP COLUMN utilities_repeat_days;
-- +goose StatementEnd
