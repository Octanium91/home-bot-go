-- +goose Up
-- +goose StatementBegin

-- A PDF sent as a file is kept with the photos (its copy in image) and read
-- from its text: purpose 'document' (a bank payment receipt).
ALTER TABLE photos
    DROP CONSTRAINT IF EXISTS photos_purpose_check,
    ADD CONSTRAINT photos_purpose_check CHECK (purpose IN ('auto', 'meter', 'document'));

-- ---------------------------------------------------------------------------
-- receipt_templates: the layouts of PDF receipts a home has learned
-- (internal/pdfreceipt). A model described the layout once (spec: its
-- labels in order and where the values are, data and no code); every later
-- receipt whose labels have the same signature is read by the bot itself.
-- ---------------------------------------------------------------------------
CREATE TABLE receipt_templates (
    id           BIGSERIAL   PRIMARY KEY,
    user_id      BIGINT      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    name         TEXT        NOT NULL DEFAULT '',
    signature    TEXT        NOT NULL,
    spec         JSONB       NOT NULL,
    model        TEXT        NOT NULL DEFAULT '',
    created_by   BIGINT      NOT NULL DEFAULT 0,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    hits         INTEGER     NOT NULL DEFAULT 0,
    last_used_at TIMESTAMPTZ,
    UNIQUE (user_id, signature)
);

-- ---------------------------------------------------------------------------
-- receipt_services: the utility of a service named on receipts, as the home
-- was told once (by its people on a card: source 'user'; by a model:
-- 'model'). service is the name folded (pdfreceipt.ServiceKey).
-- ---------------------------------------------------------------------------
CREATE TABLE receipt_services (
    user_id    BIGINT      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    service    TEXT        NOT NULL,
    category   TEXT        NOT NULL,
    source     TEXT        NOT NULL DEFAULT 'user' CHECK (source IN ('user', 'model')),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, service)
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE receipt_services;
DROP TABLE receipt_templates;
DELETE FROM photos WHERE purpose = 'document';
ALTER TABLE photos
    DROP CONSTRAINT IF EXISTS photos_purpose_check,
    ADD CONSTRAINT photos_purpose_check CHECK (purpose IN ('auto', 'meter'));
-- +goose StatementEnd
