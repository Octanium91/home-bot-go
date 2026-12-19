-- +goose Up
-- Speech recognition with a choice of provider: who turns voice messages
-- into text is a setting of the home ('' off, 'local' a speech server with
-- the OpenAI-style API, 'ollama' an audio model of the home's Ollama,
-- 'gemini' Google's model), with the address and the model of the local
-- server, the Ollama model, the language hint ('' the person's language,
-- 'auto', or a language code) and whether Google may take over when the
-- chosen provider fails (off: no tokens are spent silently).
ALTER TABLE home_settings
    ADD COLUMN voice_provider     TEXT    NOT NULL DEFAULT ''
        CONSTRAINT home_settings_voice_provider_check CHECK (voice_provider IN ('', 'local', 'ollama', 'gemini')),
    ADD COLUMN voice_local_url    TEXT    NOT NULL DEFAULT '',
    ADD COLUMN voice_local_model  TEXT    NOT NULL DEFAULT '',
    ADD COLUMN voice_ollama_model TEXT    NOT NULL DEFAULT '',
    ADD COLUMN voice_language     TEXT    NOT NULL DEFAULT ''
        CONSTRAINT home_settings_voice_language_check CHECK (voice_language IN ('', 'auto', 'uk', 'ru', 'en')),
    ADD COLUMN voice_fallback     BOOLEAN NOT NULL DEFAULT FALSE;

-- Until now a voice message was heard by Google's model while the home's
-- assistant was on and the photo reader had a key: those homes keep it.
UPDATE home_settings
   SET voice_provider = 'gemini'
 WHERE assistant_enabled AND ocr_gemini_key <> '';

-- +goose Down
ALTER TABLE home_settings
    DROP COLUMN voice_fallback,
    DROP COLUMN voice_language,
    DROP COLUMN voice_ollama_model,
    DROP COLUMN voice_local_model,
    DROP COLUMN voice_local_url,
    DROP COLUMN voice_provider;
