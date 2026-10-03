-- +goose Up
-- +goose StatementBegin

-- What an inverter is for (domain.InverterMode): a backup supply, whose
-- battery discharge, charging and full charge are news; a solar station,
-- whose battery and sun change every day and are journaled only; or auto,
-- a backup supply until the inverter produced solar power.
ALTER TABLE inverters ADD COLUMN mode TEXT NOT NULL DEFAULT 'auto'
    CHECK (mode IN ('auto', 'backup', 'solar'));

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE inverters DROP COLUMN mode;
-- +goose StatementEnd
