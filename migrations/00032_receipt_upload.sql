-- +goose Up
-- A photo or a PDF file sent with "Upload receipt" (the bill dialogue, the
-- utilities reminder) is known to be the receipt of a utilities payment
-- before it is read: as_receipt says so (nothing then checks whether it is
-- one), bill_period is the month of that payment when the sender had chosen
-- it (NULL: the month before the payment date, as for any receipt).
ALTER TABLE photos
    ADD COLUMN as_receipt  BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN bill_period DATE;

-- +goose Down
ALTER TABLE photos
    DROP COLUMN bill_period,
    DROP COLUMN as_receipt;
