-- +goose Up
-- +goose StatementBegin

-- The assistant of a home (internal/assistant): switched on by the owner,
-- with the model it talks to: the home server (Ollama, the address of the
-- photo reader) or Google (Gemini, the key of the photo reader). An empty
-- model is the photo reader's model of that provider.
ALTER TABLE home_settings
    ADD COLUMN assistant_enabled  BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN assistant_provider TEXT    NOT NULL DEFAULT 'gemini'
        CHECK (assistant_provider IN ('ollama', 'gemini')),
    ADD COLUMN assistant_model    TEXT    NOT NULL DEFAULT '';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE home_settings
    DROP COLUMN assistant_enabled,
    DROP COLUMN assistant_provider,
    DROP COLUMN assistant_model;
-- +goose StatementEnd
