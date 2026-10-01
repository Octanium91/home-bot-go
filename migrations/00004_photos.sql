-- +goose Up
-- +goose StatementBegin

-- The meters of the home (readings are asked for, reminded about and read
-- from photos for these only; empty: no meter readings at all) and who reads
-- the photos: the local Ollama first, then the Gemini API. Empty URL / model
-- names mean the defaults of the server.
ALTER TABLE home_settings
    ADD COLUMN meters             TEXT[]  NOT NULL DEFAULT '{electricity,gas,water_cold,water_hot,heating}',
    ADD COLUMN ocr_ollama_enabled BOOLEAN NOT NULL DEFAULT TRUE,
    ADD COLUMN ocr_ollama_url     TEXT    NOT NULL DEFAULT '',
    ADD COLUMN ocr_ollama_model   TEXT    NOT NULL DEFAULT '',
    ADD COLUMN ocr_gemini_enabled BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN ocr_gemini_key     TEXT    NOT NULL DEFAULT '',
    ADD COLUMN ocr_gemini_model   TEXT    NOT NULL DEFAULT '';

-- ---------------------------------------------------------------------------
-- photos: every photo sent to the bot, stored before it is read. A queue
-- (status 'queued', oldest first) feeds the background reader; the value
-- read from a meter photo waits in 'review' until the user confirms or
-- corrects it, and the meter reading recorded from it is reading_id.
-- ---------------------------------------------------------------------------
CREATE TABLE photos (
    id             BIGSERIAL   PRIMARY KEY,
    user_id        BIGINT      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    chat_id        BIGINT      NOT NULL,
    message_id     INTEGER     NOT NULL DEFAULT 0,
    reply_id       INTEGER     NOT NULL DEFAULT 0,
    file_id        TEXT        NOT NULL,
    file_unique_id TEXT        NOT NULL DEFAULT '',
    image          BYTEA,
    caption        TEXT        NOT NULL DEFAULT '',
    purpose        TEXT        NOT NULL DEFAULT 'auto' CHECK (purpose IN ('auto', 'meter')),
    period         DATE        NOT NULL,
    status         TEXT        NOT NULL DEFAULT 'queued'
                               CHECK (status IN ('queued', 'reading', 'review', 'manual', 'done')),
    meter_type     TEXT        NOT NULL DEFAULT '',
    meter_chosen   BOOLEAN     NOT NULL DEFAULT FALSE,
    value          DOUBLE PRECISION,
    kind           TEXT        NOT NULL DEFAULT '',
    read_by        TEXT        NOT NULL DEFAULT '',
    model          TEXT        NOT NULL DEFAULT '',
    confidence     DOUBLE PRECISION NOT NULL DEFAULT 0,
    readers        TEXT[]      NOT NULL DEFAULT '{}',
    tried          TEXT[]      NOT NULL DEFAULT '{}',
    failures       TEXT[]      NOT NULL DEFAULT '{}',
    reading_id     BIGINT      REFERENCES meter_readings (id) ON DELETE SET NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX photos_queue_idx ON photos (id) WHERE status IN ('queued', 'reading');
CREATE INDEX photos_user_idx ON photos (user_id, created_at);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE photos;
ALTER TABLE home_settings
    DROP COLUMN meters,
    DROP COLUMN ocr_ollama_enabled,
    DROP COLUMN ocr_ollama_url,
    DROP COLUMN ocr_ollama_model,
    DROP COLUMN ocr_gemini_enabled,
    DROP COLUMN ocr_gemini_key,
    DROP COLUMN ocr_gemini_model;
-- +goose StatementEnd
