-- +goose Up
-- +goose StatementBegin

-- The records of the grid around its events (internal/inverter/monitor,
-- trace.go): an inverter that has them on is also read lightly every couple
-- of seconds, and the samples from two minutes before a grid event to three
-- minutes after it are kept as one JSON array. Pruned with the history of
-- the home (home_settings.history_months).
ALTER TABLE inverters
    ADD COLUMN grid_trace BOOLEAN NOT NULL DEFAULT FALSE;

CREATE TABLE grid_traces (
    id          BIGSERIAL   PRIMARY KEY,
    inverter_id BIGINT      NOT NULL REFERENCES inverters (id) ON DELETE CASCADE,
    event_id    BIGINT      REFERENCES event_log (id) ON DELETE SET NULL,
    kind        TEXT        NOT NULL,
    occurred_at TIMESTAMPTZ NOT NULL,
    samples     JSONB       NOT NULL DEFAULT '[]'::jsonb,
    done        BOOLEAN     NOT NULL DEFAULT FALSE
);
CREATE INDEX grid_traces_inverter_time_idx ON grid_traces (inverter_id, occurred_at DESC);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE grid_traces;
ALTER TABLE inverters DROP COLUMN grid_trace;
-- +goose StatementEnd
