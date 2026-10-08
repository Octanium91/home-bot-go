-- +goose Up
-- +goose StatementBegin

-- Each person of the home chooses which inverter alerts reach them: all of
-- them, the important ones (the power, the battery, faults) or none; and
-- whether the alerts make no sound at night.
ALTER TABLE users
    ADD COLUMN alerts TEXT NOT NULL DEFAULT 'all' CHECK (alerts IN ('all', 'important', 'none')),
    ADD COLUMN quiet_night BOOLEAN NOT NULL DEFAULT FALSE;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE users DROP COLUMN alerts, DROP COLUMN quiet_night;
-- +goose StatementEnd
