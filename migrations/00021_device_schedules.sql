-- +goose Up
-- +goose StatementBegin

-- Actions of the devices run at set times of the home (internal/devices,
-- schedule.go). days is a bit per weekday (1 << Sunday=0 .. Saturday=6),
-- 0 runs once on on_date; minute is the local time of day. A schedule runs
-- with the rights of created_by, checked at every run.
CREATE TABLE device_schedules (
    id          BIGSERIAL PRIMARY KEY,
    home_id     BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    device_id   BIGINT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    action      TEXT NOT NULL,
    params      JSONB NOT NULL DEFAULT '{}',
    days        SMALLINT NOT NULL CHECK (days BETWEEN 0 AND 127),
    minute      SMALLINT NOT NULL CHECK (minute BETWEEN 0 AND 1439),
    on_date     DATE,
    enabled     BOOLEAN NOT NULL DEFAULT TRUE,
    paused_why  TEXT NOT NULL DEFAULT '',
    report      TEXT NOT NULL DEFAULT 'all',
    created_by  BIGINT REFERENCES users(id) ON DELETE SET NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (days > 0 OR on_date IS NOT NULL)
);
CREATE INDEX device_schedules_home_idx ON device_schedules (home_id);

-- Every occurrence of a schedule, claimed before its command goes out: the
-- unique key keeps a command from going out twice.
CREATE TABLE device_schedule_runs (
    schedule_id BIGINT NOT NULL REFERENCES device_schedules(id) ON DELETE CASCADE,
    due_at      TIMESTAMPTZ NOT NULL,
    status      TEXT NOT NULL,
    text        TEXT NOT NULL DEFAULT '',
    at          TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (schedule_id, due_at)
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE device_schedule_runs;
DROP TABLE device_schedules;
-- +goose StatementEnd
