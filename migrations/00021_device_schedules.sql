-- +goose Up
-- +goose StatementBegin

-- Actions of the devices run at times of the home (internal/devices,
-- schedule.go). kind says how spec (JSONB, domain.ScheduleSpec) reads:
-- weekly (days, times), once (date, times), interval (days, every, from,
-- to), monthly (month_days, times), sun (days, sun, offset); the times are
-- minutes of the home's day. conditions must all hold when it is due. A
-- schedule runs with the rights of created_by, checked at every run.
CREATE TABLE device_schedules (
    id          BIGSERIAL PRIMARY KEY,
    home_id     BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    device_id   BIGINT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    action      TEXT NOT NULL,
    params      JSONB NOT NULL DEFAULT '{}',
    kind        TEXT NOT NULL CHECK (kind IN ('weekly', 'once', 'interval', 'monthly', 'sun')),
    spec        JSONB NOT NULL,
    conditions  JSONB NOT NULL DEFAULT '[]',
    enabled     BOOLEAN NOT NULL DEFAULT TRUE,
    paused_why  TEXT NOT NULL DEFAULT '',
    report      TEXT NOT NULL DEFAULT 'all' CHECK (report IN ('all', 'failures')),
    created_by  BIGINT REFERENCES users(id) ON DELETE SET NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX device_schedules_home_idx ON device_schedules (home_id);
CREATE INDEX device_schedules_device_idx ON device_schedules (device_id);

-- Every occurrence of a schedule, claimed before its command goes out: the
-- unique key keeps a command from going out twice.
CREATE TABLE device_schedule_runs (
    schedule_id BIGINT NOT NULL REFERENCES device_schedules(id) ON DELETE CASCADE,
    due_at      TIMESTAMPTZ NOT NULL,
    status      TEXT NOT NULL
                CHECK (status IN ('started', 'ok', 'failed', 'no_answer', 'missed', 'unknown', 'skipped')),
    text        TEXT NOT NULL DEFAULT '',
    at          TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (schedule_id, due_at)
);
CREATE INDEX device_schedule_runs_started_idx ON device_schedule_runs (at) WHERE status = 'started';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE device_schedule_runs;
DROP TABLE device_schedules;
-- +goose StatementEnd
