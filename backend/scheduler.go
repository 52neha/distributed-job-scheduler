package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	schedulerPollInterval = time.Second
	jobExecutionTimeout   = 30 * time.Second
	maxJobsPerPoll        = 10
)

type Scheduler struct {
	db *pgxpool.Pool
}

type logJobPayload struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

func (s *Scheduler) Run(ctx context.Context) {
	ticker := time.NewTicker(schedulerPollInterval)
	defer ticker.Stop()

	log.Printf("Scheduler started; polling every %s", schedulerPollInterval)
	// Check once at startup so already-due jobs do not wait for the first tick.
	s.runDueJobs(ctx)
	for {
		select {
		case <-ctx.Done():
			log.Println("Scheduler stopped")
			return
		case <-ticker.C:
			s.runDueJobs(ctx)
		}
	}
}

func (s *Scheduler) runDueJobs(ctx context.Context) {
	for range maxJobsPerPoll {
		job, err := s.claimDueJob(ctx)
		if errors.Is(err, pgx.ErrNoRows) {
			return
		}
		if err != nil {
			log.Printf("Scheduler could not claim a due job: %v", err)
			return
		}

		executionCtx, cancel := context.WithTimeout(ctx, jobExecutionTimeout)
		err = executeJob(executionCtx, job)
		cancel()

		if err := s.recordJobResult(ctx, job.ID, err); err != nil {
			log.Printf("Could not record result for job %s: %v", job.ID, err)
		}
	}
}

func (s *Scheduler) claimDueJob(ctx context.Context) (Job, error) {
	return scanJob(s.db.QueryRow(ctx, `
		WITH due_job AS (
			SELECT id
			FROM jobs
			WHERE status = 'pending'
			  AND schedule_type = 'one_time'
			  AND run_at <= CURRENT_TIMESTAMP
			ORDER BY run_at, created_at
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		)
		UPDATE jobs AS j
		SET status = 'running',
		    attempts = attempts + 1,
		    started_at = CURRENT_TIMESTAMP,
		    finished_at = NULL,
		    last_error = NULL,
		    updated_at = CURRENT_TIMESTAMP
		FROM due_job
		WHERE j.id = due_job.id
		RETURNING
			j.id::text,
			j.name,
			COALESCE(j.description, ''),
			j.status,
			j.schedule_type,
			j.payload,
			j.run_at,
			j.attempts,
			j.max_attempts,
			j.started_at,
			j.finished_at,
			j.last_error,
			j.created_at,
			j.updated_at
	`))
}

func executeJob(ctx context.Context, job Job) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	var payload logJobPayload
	if len(job.Payload) > 0 {
		if err := json.Unmarshal(job.Payload, &payload); err != nil {
			return errors.New("job payload must be a JSON object")
		}
	}
	if payload.Type == "" {
		// The initial worker supports a safe logging task for empty/default payloads.
		payload.Type = "log"
	}
	if payload.Type != "log" {
		return errors.New("unsupported job type: " + payload.Type)
	}

	log.Printf("Job %s (%q) executed: %s", job.ID, job.Name, payload.Message)
	return nil
}

func (s *Scheduler) recordJobResult(ctx context.Context, jobID string, executionErr error) error {
	status := "succeeded"
	var lastError any
	if executionErr != nil {
		status = "failed"
		lastError = executionErr.Error()
	}

	_, err := s.db.Exec(ctx, `
		UPDATE jobs
		SET status = $2,
		    finished_at = CURRENT_TIMESTAMP,
		    last_error = $3,
		    updated_at = CURRENT_TIMESTAMP
		WHERE id::text = $1 AND status = 'running'
	`, jobID, status, lastError)
	return err
}
