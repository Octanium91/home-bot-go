-- +goose Up
-- +goose StatementBegin

-- ---------------------------------------------------------------------------
-- users: one row per Telegram user that talked to the bot.
-- ---------------------------------------------------------------------------
CREATE TABLE users (
    id          BIGSERIAL PRIMARY KEY,
    telegram_id BIGINT      NOT NULL UNIQUE,
    chat_id     BIGINT      NOT NULL,
    language    TEXT        NOT NULL DEFAULT 'en' CHECK (language IN ('en', 'uk', 'ru')),
    timezone    TEXT        NOT NULL DEFAULT 'Europe/Kyiv',
    onboarded   BOOLEAN     NOT NULL DEFAULT FALSE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ---------------------------------------------------------------------------
-- locations: the home address of a user (one per user).
-- ---------------------------------------------------------------------------
CREATE TABLE locations (
    user_id    BIGINT      PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    city       TEXT        NOT NULL,
    address    TEXT        NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ---------------------------------------------------------------------------
-- home_settings: rent / meter / notification parameters gathered by the
-- onboarding wizard and editable later from the settings menu.
-- Money is stored in minor units (kopecks / cents) to avoid float rounding.
-- ---------------------------------------------------------------------------
CREATE TABLE home_settings (
    user_id           BIGINT      PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    rent_amount       BIGINT      NOT NULL DEFAULT 0 CHECK (rent_amount >= 0),
    rent_currency     TEXT        NOT NULL DEFAULT 'UAH',
    rent_day          SMALLINT    NOT NULL DEFAULT 1  CHECK (rent_day BETWEEN 1 AND 31),
    rent_remind_days  SMALLINT    NOT NULL DEFAULT 3  CHECK (rent_remind_days BETWEEN 0 AND 28),
    meter_day         SMALLINT    NOT NULL DEFAULT 31 CHECK (meter_day BETWEEN 1 AND 31),
    meter_remind_days SMALLINT    NOT NULL DEFAULT 3  CHECK (meter_remind_days BETWEEN 0 AND 28),
    notify_hour       SMALLINT    NOT NULL DEFAULT 9  CHECK (notify_hour BETWEEN 0 AND 23),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ---------------------------------------------------------------------------
-- dialog_states: persisted Telegram dialogue FSM (onboarding wizard, input
-- prompts). Survives bot restarts.
-- ---------------------------------------------------------------------------
CREATE TABLE dialog_states (
    user_id    BIGINT      PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    state      TEXT        NOT NULL,
    data       JSONB       NOT NULL DEFAULT '{}'::jsonb,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ---------------------------------------------------------------------------
-- payments: rent payments and utility bills. period is the first day of the
-- month the payment covers.
-- ---------------------------------------------------------------------------
CREATE TABLE payments (
    id         BIGSERIAL   PRIMARY KEY,
    user_id    BIGINT      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    kind       TEXT        NOT NULL CHECK (kind IN ('rent', 'utility')),
    category   TEXT        NOT NULL DEFAULT '',
    amount     BIGINT      NOT NULL CHECK (amount >= 0),
    currency   TEXT        NOT NULL,
    period     DATE        NOT NULL,
    paid_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    note       TEXT        NOT NULL DEFAULT '',
    source     TEXT        NOT NULL DEFAULT 'manual',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX payments_user_period_idx ON payments (user_id, period);

-- ---------------------------------------------------------------------------
-- meter_readings: utility meter values entered by the user (or via OCR).
-- submitted_at is set when the user confirms submission to the provider.
-- ---------------------------------------------------------------------------
CREATE TABLE meter_readings (
    id            BIGSERIAL      PRIMARY KEY,
    user_id       BIGINT         NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    meter_type    TEXT           NOT NULL,
    value         NUMERIC(14, 3) NOT NULL,
    period        DATE           NOT NULL,
    taken_at      TIMESTAMPTZ    NOT NULL DEFAULT now(),
    submitted_at  TIMESTAMPTZ,
    source        TEXT           NOT NULL DEFAULT 'manual',
    photo_file_id TEXT           NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ    NOT NULL DEFAULT now()
);
CREATE INDEX meter_readings_user_period_idx ON meter_readings (user_id, period);

-- ---------------------------------------------------------------------------
-- reminder_log: idempotency ledger for the scheduler. One row per reminder
-- actually sent (kind = rent|meter, stage = before|due|overdue:YYYY-MM-DD).
-- ---------------------------------------------------------------------------
CREATE TABLE reminder_log (
    user_id BIGINT      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    kind    TEXT        NOT NULL,
    period  DATE        NOT NULL,
    stage   TEXT        NOT NULL,
    sent_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, kind, period, stage)
);

-- ---------------------------------------------------------------------------
-- inverters: discovered / configured inverters. Nothing about the hardware is
-- hard-coded: model, address, protocol and rated power all live here.
-- ---------------------------------------------------------------------------
CREATE TABLE inverters (
    id                 BIGSERIAL   PRIMARY KEY,
    user_id            BIGINT      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    name               TEXT        NOT NULL DEFAULT 'Inverter',
    model              TEXT        NOT NULL DEFAULT '',
    serial             TEXT        NOT NULL DEFAULT '',
    host               TEXT        NOT NULL,
    port               INTEGER     NOT NULL,
    protocol           TEXT        NOT NULL CHECK (protocol IN ('modbus_tcp', 'solarman_v5')),
    logger_serial      BIGINT      NOT NULL DEFAULT 0,
    unit_id            SMALLINT    NOT NULL DEFAULT 1,
    rated_power_w      INTEGER     NOT NULL DEFAULT 0,
    rated_power_source TEXT        NOT NULL DEFAULT '',
    battery_low_pct    SMALLINT    NOT NULL DEFAULT 30 CHECK (battery_low_pct BETWEEN 1 AND 99),
    -- DOUBLE PRECISION, not REAL: the threshold is a user-typed float64 that is
    -- shown back verbatim, and float4 would turn 70.3 into 70.30000305175781.
    overheat_temp_c    DOUBLE PRECISION NOT NULL DEFAULT 65,
    enabled            BOOLEAN     NOT NULL DEFAULT TRUE,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_seen_at       TIMESTAMPTZ
);
CREATE UNIQUE INDEX inverters_user_host_port_idx ON inverters (user_id, host, port);

-- ---------------------------------------------------------------------------
-- inverter_alerts: per-inverter notification toggles, one row per event type.
-- ---------------------------------------------------------------------------
CREATE TABLE inverter_alerts (
    inverter_id BIGINT  NOT NULL REFERENCES inverters (id) ON DELETE CASCADE,
    event       TEXT    NOT NULL,
    enabled     BOOLEAN NOT NULL DEFAULT TRUE,
    PRIMARY KEY (inverter_id, event)
);

-- ---------------------------------------------------------------------------
-- inverter_state: persisted telemetry FSM state (serialized domain.InverterState)
-- so that "condition lasted > 30 min" timers survive restarts.
-- ---------------------------------------------------------------------------
CREATE TABLE inverter_state (
    inverter_id BIGINT      PRIMARY KEY REFERENCES inverters (id) ON DELETE CASCADE,
    state       JSONB       NOT NULL DEFAULT '{}'::jsonb,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ---------------------------------------------------------------------------
-- inverter_events: history of detected events (grid lost, battery low, ...).
-- ---------------------------------------------------------------------------
CREATE TABLE inverter_events (
    id          BIGSERIAL   PRIMARY KEY,
    inverter_id BIGINT      NOT NULL REFERENCES inverters (id) ON DELETE CASCADE,
    event       TEXT        NOT NULL,
    occurred_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    details     JSONB       NOT NULL DEFAULT '{}'::jsonb,
    notified    BOOLEAN     NOT NULL DEFAULT FALSE
);
CREATE INDEX inverter_events_inv_time_idx ON inverter_events (inverter_id, occurred_at DESC);

-- ---------------------------------------------------------------------------
-- inverter_telemetry: down-sampled telemetry history (about one row per minute
-- per inverter) for status trends and debugging.
-- ---------------------------------------------------------------------------
CREATE TABLE inverter_telemetry (
    inverter_id     BIGINT      NOT NULL REFERENCES inverters (id) ON DELETE CASCADE,
    taken_at        TIMESTAMPTZ NOT NULL,
    battery_soc     SMALLINT    NOT NULL DEFAULT 0,
    battery_power_w INTEGER     NOT NULL DEFAULT 0,
    grid_power_w    INTEGER     NOT NULL DEFAULT 0,
    load_power_w    INTEGER     NOT NULL DEFAULT 0,
    pv_power_w      INTEGER     NOT NULL DEFAULT 0,
    gen_power_w     INTEGER     NOT NULL DEFAULT 0,
    temp_c          DOUBLE PRECISION NOT NULL DEFAULT 0,
    grid_present    BOOLEAN     NOT NULL DEFAULT TRUE,
    PRIMARY KEY (inverter_id, taken_at)
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS inverter_telemetry;
DROP TABLE IF EXISTS inverter_events;
DROP TABLE IF EXISTS inverter_state;
DROP TABLE IF EXISTS inverter_alerts;
DROP TABLE IF EXISTS inverters;
DROP TABLE IF EXISTS reminder_log;
DROP TABLE IF EXISTS meter_readings;
DROP TABLE IF EXISTS payments;
DROP TABLE IF EXISTS dialog_states;
DROP TABLE IF EXISTS home_settings;
DROP TABLE IF EXISTS locations;
DROP TABLE IF EXISTS users;
-- +goose StatementEnd
