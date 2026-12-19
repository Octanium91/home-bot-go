-- +goose Up
-- Limits on the requests to the paid models, set by the owner of a home
-- (domain.AILimits): requests of the home a day and a month, of one person
-- a day, and requests with Google Search a month, counted from ai_usage
-- (the providers of the home's own machine are not counted). 0 is no
-- limit, the default.
ALTER TABLE home_settings
    ADD COLUMN ai_limit_home_day       INTEGER NOT NULL DEFAULT 0 CHECK (ai_limit_home_day >= 0),
    ADD COLUMN ai_limit_home_month     INTEGER NOT NULL DEFAULT 0 CHECK (ai_limit_home_month >= 0),
    ADD COLUMN ai_limit_person_day     INTEGER NOT NULL DEFAULT 0 CHECK (ai_limit_person_day >= 0),
    ADD COLUMN ai_limit_searches_month INTEGER NOT NULL DEFAULT 0 CHECK (ai_limit_searches_month >= 0);

-- ai_limit_notices: the owner was told that a limit was reached in a period
-- (the day, or the first day of the month, by the home's local date), so
-- that they are told once. Pruned with ai_usage.
CREATE TABLE ai_limit_notices (
    user_id BIGINT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    kind    TEXT   NOT NULL CHECK (kind IN ('home_day', 'home_month', 'person_day', 'searches_month')),
    period  DATE   NOT NULL,
    PRIMARY KEY (user_id, kind, period)
);

-- +goose Down
DROP TABLE IF EXISTS ai_limit_notices;
ALTER TABLE home_settings
    DROP COLUMN ai_limit_searches_month,
    DROP COLUMN ai_limit_person_day,
    DROP COLUMN ai_limit_home_month,
    DROP COLUMN ai_limit_home_day;
