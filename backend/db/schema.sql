
CREATE TABLE IF NOT EXISTS jobs (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),

    name VARCHAR(150) NOT NULL,

    description TEXT,

    status VARCHAR(30) NOT NULL DEFAULT 'pending',

    schedule_type VARCHAR(30) NOT NULL DEFAULT 'one_time',

    payload JSONB NOT NULL DEFAULT '{}'::jsonb,

    run_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,

    attempts INTEGER NOT NULL DEFAULT 0,

    max_attempts INTEGER NOT NULL DEFAULT 3,

    started_at TIMESTAMPTZ,

    finished_at TIMESTAMPTZ,

    last_error TEXT,

    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,

    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_jobs_pending_run_at
    ON jobs (run_at)
    WHERE status = 'pending';
