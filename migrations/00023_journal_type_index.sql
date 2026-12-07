-- +goose Up
-- +goose StatementBegin

-- The home status looks for one type of entry over a month (the last
-- Telegram outage); with many devices the month holds hundreds of thousands
-- of device entries, which it read and dropped.
CREATE INDEX event_log_type_time_idx ON event_log (type, occurred_at);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX event_log_type_time_idx;
-- +goose StatementEnd
