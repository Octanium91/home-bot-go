-- +goose Up
-- +goose StatementBegin

-- ---------------------------------------------------------------------------
-- event_log: the house event journal. Every event the bot observes or causes
-- (inverter events, connectivity, reminders, payments, devices), kept for the
-- owner's history_months so the history can be analysed later. user_id is
-- NULL for entries about the whole bot (Telegram unreachable, bot down); an
-- entry outlives its inverter (inverter_id becomes NULL).
-- ---------------------------------------------------------------------------
CREATE TABLE event_log (
    id          BIGSERIAL   PRIMARY KEY,
    user_id     BIGINT      REFERENCES users (id) ON DELETE CASCADE,
    inverter_id BIGINT      REFERENCES inverters (id) ON DELETE SET NULL,
    category    TEXT        NOT NULL,
    type        TEXT        NOT NULL,
    occurred_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    details     JSONB       NOT NULL DEFAULT '{}'::jsonb,
    notified    BOOLEAN     NOT NULL DEFAULT FALSE
);
CREATE INDEX event_log_user_time_idx ON event_log (user_id, occurred_at);
CREATE INDEX event_log_inverter_time_idx ON event_log (inverter_id, occurred_at DESC);
CREATE INDEX event_log_time_idx ON event_log (occurred_at);

-- The inverter events move into the journal.
INSERT INTO event_log (user_id, inverter_id, category, type, occurred_at, details, notified)
SELECT i.user_id, e.inverter_id, 'inverter', e.event, e.occurred_at, e.details, e.notified
  FROM inverter_events e
  JOIN inverters i ON i.id = e.inverter_id
 ORDER BY e.id;
DROP TABLE inverter_events;

-- How long the journal and the telemetry history are kept, in months.
ALTER TABLE home_settings
    ADD COLUMN history_months SMALLINT NOT NULL DEFAULT 3 CHECK (history_months BETWEEN 1 AND 24);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
CREATE TABLE inverter_events (
    id          BIGSERIAL   PRIMARY KEY,
    inverter_id BIGINT      NOT NULL REFERENCES inverters (id) ON DELETE CASCADE,
    event       TEXT        NOT NULL,
    occurred_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    details     JSONB       NOT NULL DEFAULT '{}'::jsonb,
    notified    BOOLEAN     NOT NULL DEFAULT FALSE
);
CREATE INDEX inverter_events_inv_time_idx ON inverter_events (inverter_id, occurred_at DESC);
INSERT INTO inverter_events (inverter_id, event, occurred_at, details, notified)
SELECT inverter_id, type, occurred_at, details, notified
  FROM event_log
 WHERE category = 'inverter' AND inverter_id IS NOT NULL
 ORDER BY id;
DROP TABLE event_log;
ALTER TABLE home_settings DROP COLUMN history_months;
-- +goose StatementEnd
