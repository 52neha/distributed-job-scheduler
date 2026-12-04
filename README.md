
# Distributed Job Scheduler

A full-stack distributed job orchestration platform built with
Go, React, TypeScript, PostgreSQL and Redis.

## Current Features

- React and TypeScript dashboard with separate overview, jobs, job editor, workflow, and worker pages
- Go REST API backed by PostgreSQL
- Interval-based recurring jobs (one minute to thirty days)
- PostgreSQL outbox and Redis Streams dispatch
- Concurrent worker pool with execution timeouts, retries, and stale-worker recovery
- Worker heartbeats and live worker status monitoring in the dashboard
- Per-attempt execution history
- Job dependency graphs with cycle prevention and prerequisite-aware dispatch
- Email and password accounts with expiring server-side sessions and admin/member roles

## Prerequisites

- Go
- Node.js LTS and npm
- Git

## Run the Backend

Start PostgreSQL and Redis from the repository root:

```powershell
docker compose up -d postgres redis
```

In a second PowerShell terminal, from the repository root:

```powershell
$env:DATABASE_URL="postgres://scheduler_user:local_dev_password@localhost:5432/scheduler_db?sslmode=disable"
$env:REDIS_ADDR="localhost:6379"
$env:WORKER_CONCURRENCY="3"
go run ./backend
```

Health endpoint: http://localhost:8080/api/health

Register from the dashboard. The first account is an administrator; later accounts are members. Members can access only their own jobs, while administrators can access all jobs and worker monitoring. Passwords are stored as salted PBKDF2-SHA256 hashes, and sessions expire after seven days. Set `$env:COOKIE_SECURE="true"` when serving over HTTPS.

The API applies versioned SQL files from `migrations/` at startup. Existing
recurring jobs without a stored interval are migrated to a five-minute
interval. `WORKER_CONCURRENCY` defaults to 3 and can be set from 1 to 32. Workers report heartbeats every five seconds. The dashboard marks a worker stale after 15 seconds without a heartbeat; graceful shutdowns are recorded as stopped.

## Scheduling and Job Payloads

One-time jobs run at `run_at`. Recurring jobs use a fixed interval in
`interval_seconds`, from 60 to 2,592,000 seconds. If the service was offline
for multiple recurring intervals, it runs once and schedules the next future
interval instead of replaying every missed occurrence.

Workers support three allow-listed task types:

```json
{"type":"log","message":"Rebuild the daily report"}
```

`sum` calculates and records the result of a bounded list of numbers:

```json
{"type":"sum","values":[2,3,5]}
```

`delay` waits for 0-25 seconds, which is useful for exercising worker
concurrency and timeouts:

```json
{"type":"delay","seconds":5}
```

An omitted type defaults to `log`; unsupported task types fail and follow the
retry policy. Jobs get up to three attempts by default, with exponential
backoff (from five seconds up to five minutes). A worker that does not finish
within 30 seconds is stopped; the scheduler reclaims an expired 45-second
lease and retries it when attempts remain.

## Authentication and Job API

- `POST /api/auth/register` creates an account and session.
- `POST /api/auth/login` creates a session.
- `GET /api/auth/me` returns the signed-in user.
- `POST /api/auth/logout` revokes the current session.

All job and worker endpoints require a signed-in session. Job data is scoped to its owner; administrators can access all jobs and worker status.

- `POST /api/v1/jobs` creates a job.
- `GET /api/v1/jobs` lists jobs.
- `GET /api/v1/jobs/{id}` retrieves one job.
- `PATCH /api/v1/jobs/{id}` updates supplied job fields (`name`, `description`,
  `schedule_type`, `interval_seconds`, `payload`, `run_at`, or `max_attempts`).
- `DELETE /api/v1/jobs/{id}` deletes a job and returns `204 No Content`.
- `GET /api/v1/jobs/{id}/runs` returns up to 100 recent execution attempts.
- `GET /api/v1/jobs/{id}/dependencies` lists prerequisite job IDs.
- `PUT /api/v1/jobs/{id}/dependencies` replaces a pending one-time job prerequisite list. The graph rejects cycles; dependent jobs run after every prerequisite succeeds.
- `GET /api/v1/workers` lists worker status, current job, and last heartbeat.

Item endpoints return `404 Not Found` when the job ID does not exist. Updates
validate names, schedule types, and JSON payloads using the job creation rules.

## Run the Frontend

In another terminal:

```bash
cd frontend
npm install
npm run dev
```

## Run the Production Stack with Docker

Copy the environment template and replace both placeholder passwords with
long random values. The PostgreSQL password must match in `POSTGRES_PASSWORD`
and `DATABASE_URL`; use URL-safe characters such as hexadecimal digits.

```powershell
Copy-Item .env.example .env
notepad .env
docker compose -f docker-compose.prod.yml up -d --build
```

Open http://localhost:8081. The frontend container serves the built React app
and proxies API requests to the Go service. PostgreSQL and Redis are not
published on host ports. The API applies database migrations at startup, and
Compose waits for PostgreSQL and Redis health checks before starting it.
Persistent data is stored in named Docker volumes. Stop the stack with:

```powershell
docker compose -f docker-compose.prod.yml down
```

The Compose stack serves HTTP by default for local verification. For a public
HTTPS deployment, put a TLS reverse proxy in front of the frontend and set
`COOKIE_SECURE=true` in `.env` before starting the stack. Back up the named
PostgreSQL and Redis volumes before upgrading or moving hosts.

## Continuous Integration

GitHub Actions runs on pushes and pull requests targeting `main`, and can also
be started manually from the Actions tab. The workflow builds the Go API,
installs the frontend from its lockfile and builds it, then builds both
production Docker images. It does not publish images or deploy the application.

## Roadmap

- Deploy the production Compose stack to a public HTTPS host
