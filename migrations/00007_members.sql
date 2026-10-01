-- +goose Up
-- +goose StatementBegin

-- The people of the home. The bot serves one home: its first user is the
-- superuser (home_id NULL: the home's data is stored under their id), the
-- others are members invited by the superuser (home_id = the superuser),
-- with the role admin or observer. A removed member keeps their row
-- (removed_at) so that what they recorded still names them; a blocked one
-- is kept out until let in again.
ALTER TABLE users
    ADD COLUMN role       TEXT        NOT NULL DEFAULT 'observer'
                                      CHECK (role IN ('superuser', 'admin', 'observer')),
    ADD COLUMN home_id    BIGINT      REFERENCES users (id) ON DELETE CASCADE,
    ADD COLUMN name       TEXT        NOT NULL DEFAULT '',
    ADD COLUMN username   TEXT        NOT NULL DEFAULT '',
    ADD COLUMN blocked    BOOLEAN     NOT NULL DEFAULT FALSE,
    ADD COLUMN removed_at TIMESTAMPTZ,
    ADD COLUMN invited_by BIGINT      REFERENCES users (id) ON DELETE SET NULL;

-- Everybody who used the bot so far had a home of their own and keeps it,
-- as its superuser.
UPDATE users SET role = 'superuser';

-- A superuser has no home_id (the home is theirs), a member has one. The
-- schema allows a home per superuser; that the bot has one is the rule of
-- the service that lets people in (Home.Admit).
ALTER TABLE users ADD CONSTRAINT users_home_of_members CHECK ((role = 'superuser') = (home_id IS NULL));
CREATE INDEX users_home_idx ON users (home_id) WHERE home_id IS NOT NULL;

-- Invitations: a one-time token (only its hash is kept) with a role and an
-- expiry.
CREATE TABLE invites (
    id         BIGSERIAL   PRIMARY KEY,
    home_id    BIGINT      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    role       TEXT        NOT NULL CHECK (role IN ('admin', 'observer')),
    token_hash BYTEA       NOT NULL UNIQUE,
    created_by BIGINT      REFERENCES users (id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL,
    used_at    TIMESTAMPTZ,
    used_by    BIGINT      REFERENCES users (id) ON DELETE SET NULL,
    revoked_at TIMESTAMPTZ
);
CREATE INDEX invites_home_idx ON invites (home_id, created_at);

-- Who recorded what: payments and meter readings (and who confirmed the
-- submission), who sent a photo, who caused a journal entry. Everything
-- recorded before was recorded by the home's own user.
ALTER TABLE payments ADD COLUMN created_by BIGINT REFERENCES users (id) ON DELETE SET NULL;
ALTER TABLE meter_readings
    ADD COLUMN created_by   BIGINT REFERENCES users (id) ON DELETE SET NULL,
    ADD COLUMN submitted_by BIGINT REFERENCES users (id) ON DELETE SET NULL;
ALTER TABLE photos ADD COLUMN sent_by BIGINT REFERENCES users (id) ON DELETE SET NULL;
ALTER TABLE event_log ADD COLUMN actor_id BIGINT REFERENCES users (id) ON DELETE SET NULL;
UPDATE payments SET created_by = user_id;
UPDATE meter_readings SET created_by = user_id;
UPDATE meter_readings SET submitted_by = user_id WHERE submitted_at IS NOT NULL;
UPDATE photos SET sent_by = user_id;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE event_log DROP COLUMN actor_id;
ALTER TABLE photos DROP COLUMN sent_by;
ALTER TABLE meter_readings DROP COLUMN created_by, DROP COLUMN submitted_by;
ALTER TABLE payments DROP COLUMN created_by;
DROP TABLE invites;
DROP INDEX users_home_idx;
ALTER TABLE users DROP CONSTRAINT users_home_of_members;
-- The members' rows go: before this migration every user had a home of
-- their own.
DELETE FROM users WHERE home_id IS NOT NULL;
ALTER TABLE users
    DROP COLUMN role,
    DROP COLUMN home_id,
    DROP COLUMN name,
    DROP COLUMN username,
    DROP COLUMN blocked,
    DROP COLUMN removed_at,
    DROP COLUMN invited_by;
-- +goose StatementEnd
