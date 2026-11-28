
# Distributed Job Scheduler

A full-stack distributed job orchestration platform built with
Go, React, TypeScript, PostgreSQL and Redis.

## Current Features

- Go HTTP API
- Health check endpoint
- React and TypeScript frontend
- Frontend-to-backend connectivity
- Basic service availability handling

## Prerequisites

- Go
- Node.js LTS and npm
- Git

## Run the Backend

From the repository root:

```bash
$env:DATABASE_URL="postgres://scheduler_user:local_dev_password@localhost:5432/scheduler_db?sslmode=disable"
go run ./backend
```

Health endpoint: http://localhost:8080/api/health

Start PostgreSQL first with `docker compose up -d postgres`. The API applies
versioned SQL files from `migrations/` at startup, including on an existing
database volume.

## Job API

- `POST /api/v1/jobs` creates a job.
- `GET /api/v1/jobs` lists jobs.
- `GET /api/v1/jobs/{id}` retrieves one job.
- `PATCH /api/v1/jobs/{id}` updates supplied job fields (`name`, `description`,
  `schedule_type`, `payload`, or `run_at`).
- `DELETE /api/v1/jobs/{id}` deletes a job and returns `204 No Content`.

Item endpoints return `404 Not Found` when the job ID does not exist. Updates
validate names, schedule types, and JSON payloads using the job creation rules.

The Go process runs a PostgreSQL-backed scheduler that claims due `one_time`
jobs with row locking, then records them as `succeeded` or `failed`. The first
built-in handler is a safe `log` task; its payload can include `{"type":"log",
"message":"hello"}`. An omitted type defaults to `log`. Recurring jobs are not
dispatched yet.

## Run the Frontend

In another terminal:

```bash
cd frontend
npm install
npm run dev
```

## Roadmap

- Job CRUD and PostgreSQL persistence
- Scheduling engine
- Redis-based task dispatch
- Distributed workers
- Retry and recovery mechanisms
- Execution monitoring and workflow visualization
