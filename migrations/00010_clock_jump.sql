-- +goose Up
-- +goose StatementBegin

-- On 2026-10-03 at 00:36 UTC the server's clock ran ahead to 2028-03-10 for
-- some 24 minutes, so the inverter history and the journal of that time are
-- dated in the future. Their real time is unknown, so they go: a row stamped
-- more than a day ahead cannot be right on any installation.
DELETE FROM inverter_telemetry WHERE taken_at > now() + interval '1 day';
DELETE FROM event_log WHERE occurred_at > now() + interval '1 day';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
-- The deleted rows are not restored.
SELECT 1;
-- +goose StatementEnd
