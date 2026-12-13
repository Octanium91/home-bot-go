-- +goose Up
-- +goose StatementBegin

-- The voltage of the grid (internal/inverter/monitor, evaluateVoltage): a
-- history row keeps the lowest and the highest voltage of every sample of
-- its minute (grid_voltage_v is the last one only), and a day counts the
-- times the voltage left the norm (the grid_voltage events of the journal).
-- The rows written before keep NULL: the day takes grid_voltage_v for them.
ALTER TABLE inverter_telemetry
    ADD COLUMN grid_voltage_min_v DOUBLE PRECISION,
    ADD COLUMN grid_voltage_max_v DOUBLE PRECISION;

ALTER TABLE inverter_days
    ADD COLUMN voltage_episodes INTEGER NOT NULL DEFAULT 0;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE inverter_days DROP COLUMN voltage_episodes;
ALTER TABLE inverter_telemetry DROP COLUMN grid_voltage_min_v, DROP COLUMN grid_voltage_max_v;
-- +goose StatementEnd
