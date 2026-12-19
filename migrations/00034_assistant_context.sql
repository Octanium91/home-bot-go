-- +goose Up
-- What the assistant of a home may take besides the question itself
-- (domain.AssistantSettings): the memory of a person's conversation (off,
-- short: the last turns in the bot's memory, log: the last turns read from
-- assistant_requests), whether it opens the links a person sent it, and
-- whether Google's model may fetch a page the bot could not read.
ALTER TABLE home_settings
    ADD COLUMN assistant_memory      TEXT    NOT NULL DEFAULT 'short'
        CHECK (assistant_memory IN ('off', 'short', 'log')),
    ADD COLUMN assistant_links       BOOLEAN NOT NULL DEFAULT TRUE,
    ADD COLUMN assistant_url_context BOOLEAN NOT NULL DEFAULT FALSE;

-- The lasting memory reads a person's last questions.
CREATE INDEX assistant_requests_actor ON assistant_requests (user_id, actor_id, asked_at);

-- +goose Down
DROP INDEX IF EXISTS assistant_requests_actor;
ALTER TABLE home_settings
    DROP COLUMN assistant_url_context,
    DROP COLUMN assistant_links,
    DROP COLUMN assistant_memory;
