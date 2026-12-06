-- +goose Up
-- +goose StatementBegin

-- The devices of the home (an ESP board, a Raspberry Pi) talking to the bot
-- over MQTT (internal/devices, docs/DEVICES.md). device_id is the id in the
-- topics; key signs the messages, sealed (internal/secret). The manifest
-- and the state are the device's last ones, as it sent them. helpers are
-- the actions a helper may use besides the owner.
CREATE TABLE devices (
    id          BIGSERIAL PRIMARY KEY,
    home_id     BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    device_id   TEXT NOT NULL UNIQUE,
    key         TEXT NOT NULL,
    manifest    JSONB,
    manifest_at TIMESTAMPTZ,
    state       JSONB,
    state_at    TIMESTAMPTZ,
    online      BOOLEAN NOT NULL DEFAULT FALSE,
    status_at   TIMESTAMPTZ,
    helpers     TEXT[] NOT NULL DEFAULT '{}',
    created_by  BIGINT REFERENCES users(id) ON DELETE SET NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX devices_home_idx ON devices (home_id);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE devices;
-- +goose StatementEnd
