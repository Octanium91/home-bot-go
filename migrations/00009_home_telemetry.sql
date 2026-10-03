-- +goose Up
-- +goose StatementBegin

-- More of the inverter in its minute history: the grid's voltage and
-- frequency, the battery's voltage and temperature, the inverter's own
-- output and the lifetime energy counters (kWh; NULL where the device does
-- not report one or the reading was a glitch, see monitor.acceptEnergy).
ALTER TABLE inverter_telemetry
    ADD COLUMN grid_voltage_v        DOUBLE PRECISION,
    ADD COLUMN grid_frequency_hz     DOUBLE PRECISION,
    ADD COLUMN battery_voltage_v     DOUBLE PRECISION,
    ADD COLUMN battery_temp_c        DOUBLE PRECISION,
    ADD COLUMN inverter_power_w      INTEGER,
    ADD COLUMN grid_import_kwh       DOUBLE PRECISION,
    ADD COLUMN grid_export_kwh       DOUBLE PRECISION,
    ADD COLUMN load_kwh              DOUBLE PRECISION,
    ADD COLUMN pv_kwh                DOUBLE PRECISION,
    ADD COLUMN battery_charge_kwh    DOUBLE PRECISION,
    ADD COLUMN battery_discharge_kwh DOUBLE PRECISION;

-- A day of the home (its local date) per inverter, kept for good while the
-- minute history and the journal are pruned (home_settings.history_months):
-- the energy of the day, the lifetime counters at its end, the outages and
-- the extremes of the grid and the battery. The monitor folds the history
-- and the journal into it every 15 minutes (RollUpDay).
CREATE TABLE inverter_days (
    inverter_id                 BIGINT  NOT NULL REFERENCES inverters (id) ON DELETE CASCADE,
    day                         DATE    NOT NULL,
    samples                     INTEGER NOT NULL,
    grid_import_kwh             DOUBLE PRECISION,
    grid_export_kwh             DOUBLE PRECISION,
    load_kwh                    DOUBLE PRECISION,
    pv_kwh                      DOUBLE PRECISION,
    battery_charge_kwh          DOUBLE PRECISION,
    battery_discharge_kwh       DOUBLE PRECISION,
    grid_import_total_kwh       DOUBLE PRECISION,
    grid_export_total_kwh       DOUBLE PRECISION,
    load_total_kwh              DOUBLE PRECISION,
    pv_total_kwh                DOUBLE PRECISION,
    battery_charge_total_kwh    DOUBLE PRECISION,
    battery_discharge_total_kwh DOUBLE PRECISION,
    outages                     INTEGER NOT NULL DEFAULT 0,
    off_grid_minutes            INTEGER NOT NULL DEFAULT 0,
    longest_outage_minutes      INTEGER,
    grid_voltage_min            DOUBLE PRECISION,
    grid_voltage_avg            DOUBLE PRECISION,
    grid_voltage_max            DOUBLE PRECISION,
    grid_frequency_min          DOUBLE PRECISION,
    grid_frequency_max          DOUBLE PRECISION,
    battery_voltage_min         DOUBLE PRECISION,
    battery_voltage_max         DOUBLE PRECISION,
    battery_temp_min            DOUBLE PRECISION,
    battery_temp_max            DOUBLE PRECISION,
    updated_at                  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (inverter_id, day)
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE inverter_days;
ALTER TABLE inverter_telemetry
    DROP COLUMN grid_voltage_v,
    DROP COLUMN grid_frequency_hz,
    DROP COLUMN battery_voltage_v,
    DROP COLUMN battery_temp_c,
    DROP COLUMN inverter_power_w,
    DROP COLUMN grid_import_kwh,
    DROP COLUMN grid_export_kwh,
    DROP COLUMN load_kwh,
    DROP COLUMN pv_kwh,
    DROP COLUMN battery_charge_kwh,
    DROP COLUMN battery_discharge_kwh;
-- +goose StatementEnd
