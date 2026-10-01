-- +goose Up
-- +goose StatementBegin

-- Rent is optional: an owned home has none (no rent reminders, no rent in
-- the home status or in /pay; rent_currency stays the household currency).
-- A home whose rent was 0 had no rent. utilities_enabled shows the utility
-- payments of the month in the home status.
ALTER TABLE home_settings
    ADD COLUMN rent_enabled      BOOLEAN NOT NULL DEFAULT TRUE,
    ADD COLUMN utilities_enabled BOOLEAN NOT NULL DEFAULT TRUE;
UPDATE home_settings SET rent_enabled = rent_amount > 0;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE home_settings
    DROP COLUMN rent_enabled,
    DROP COLUMN utilities_enabled;
-- +goose StatementEnd
