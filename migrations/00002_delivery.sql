-- +goose Up
-- +goose StatementBegin

-- ---------------------------------------------------------------------------
-- outbox: notifications (alerts, reminders) that could not be delivered
-- because Telegram was unreachable. Kept until sent, so they survive restarts
-- and power cuts.
-- ---------------------------------------------------------------------------
CREATE TABLE outbox (
    id         BIGSERIAL   PRIMARY KEY,
    chat_id    BIGINT      NOT NULL,
    text       TEXT        NOT NULL,
    buttons    JSONB       NOT NULL DEFAULT '[]'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ---------------------------------------------------------------------------
-- bot_outages: periods the bot could not reach Telegram ('offline') or did
-- not run at all ('down': server off, container stopped). readings keeps the
-- last inverter samples before a 'down' period. Reported to the users once
-- Telegram answers again.
-- ---------------------------------------------------------------------------
CREATE TABLE bot_outages (
    id         BIGSERIAL   PRIMARY KEY,
    kind       TEXT        NOT NULL CHECK (kind IN ('offline', 'down')),
    started_at TIMESTAMPTZ NOT NULL,
    ended_at   TIMESTAMPTZ,
    readings   JSONB       NOT NULL DEFAULT '[]'::jsonb,
    reported   BOOLEAN     NOT NULL DEFAULT FALSE
);

-- ---------------------------------------------------------------------------
-- bot_heartbeat: when the bot was last known to run (a single row). A gap
-- found at the next start is recorded as a 'down' outage.
-- ---------------------------------------------------------------------------
CREATE TABLE bot_heartbeat (
    id       SMALLINT    PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    alive_at TIMESTAMPTZ NOT NULL
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS bot_heartbeat;
DROP TABLE IF EXISTS bot_outages;
DROP TABLE IF EXISTS outbox;
-- +goose StatementEnd
