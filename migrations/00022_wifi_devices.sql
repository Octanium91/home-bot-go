-- +goose Up
-- +goose StatementBegin

-- Wi-Fi devices of their maker's protocol (Tuya, Xiaomi, Shelly, ...) kept
-- next to the devices of the bot's own MQTT protocol (internal/devices,
-- driver.go). kind is "mqtt" or the brand; config is what the driver keeps
-- of the device (its address, protocol version, data points); key holds
-- its secret (a Tuya local key, a Xiaomi token, a password; "" for none),
-- sealed like the MQTT keys.
ALTER TABLE devices ADD COLUMN kind TEXT NOT NULL DEFAULT 'mqtt';
ALTER TABLE devices ADD COLUMN config JSONB;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE devices DROP COLUMN config;
ALTER TABLE devices DROP COLUMN kind;
-- +goose StatementEnd
