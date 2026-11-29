ALTER TABLE jobs
    ADD COLUMN IF NOT EXISTS interval_seconds INTEGER,
    ADD COLUMN IF NOT EXISTS retry_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS lease_expires_at TIMESTAMPTZ;

-- Existing recurring examples have no stored cadence; preserve the project's
-- documented five-minute example when upgrading them.
UPDATE jobs
SET interval_seconds = 300
WHERE schedule_type = 'recurring'
  AND interval_seconds IS NULL;

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conname = 'jobs_interval_seconds_check'
          AND conrelid = 'jobs'::regclass
    ) THEN
        ALTER TABLE jobs
            ADD CONSTRAINT jobs_interval_seconds_check
            CHECK (
                (schedule_type = 'one_time' AND interval_seconds IS NULL)
                OR (schedule_type = 'recurring' AND interval_seconds BETWEEN 60 AND 2592000)
            );
    END IF;
END
$$;

CREATE INDEX IF NOT EXISTS idx_jobs_due
    ON jobs (COALESCE(retry_at, run_at), run_at)
    WHERE status = 'pending';

CREATE TABLE IF NOT EXISTS job_runs (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    job_id UUID NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
    scheduled_for TIMESTAMPTZ NOT NULL,
    attempt INTEGER NOT NULL,
    status VARCHAR(20) NOT NULL DEFAULT 'running',
    started_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    finished_at TIMESTAMPTZ,
    output TEXT,
    error TEXT,
    CONSTRAINT job_runs_attempt_check CHECK (attempt > 0)
);

CREATE INDEX IF NOT EXISTS idx_job_runs_job_started
    ON job_runs (job_id, started_at DESC);

CREATE TABLE IF NOT EXISTS job_outbox (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    job_id UUID NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
    scheduled_for TIMESTAMPTZ NOT NULL,
    attempt INTEGER NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    published_at TIMESTAMPTZ,
    CONSTRAINT job_outbox_attempt_check CHECK (attempt > 0)
);

CREATE INDEX IF NOT EXISTS idx_job_outbox_unpublished
    ON job_outbox (created_at)
    WHERE published_at IS NULL;
