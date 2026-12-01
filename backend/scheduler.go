package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

const (
	schedulerPollInterval = time.Second
	workerLeaseDuration   = 45 * time.Second
	retryBaseDelay        = 5 * time.Second
	retryMaxDelay         = 5 * time.Minute
	maxJobsPerPoll        = 50
	jobQueueStream        = "scheduler:jobs"
	jobWorkerGroup        = "scheduler-workers"
)

type Scheduler struct {
	db    *pgxpool.Pool
	queue *redis.Client
}

type QueueMessage struct {
	JobID        string    `json:"job_id"`
	ScheduledFor time.Time `json:"scheduled_for"`
	Attempt      int       `json:"attempt"`
}

func (s *Scheduler) Run(ctx context.Context) {
	ticker := time.NewTicker(schedulerPollInterval)
	defer ticker.Stop()

	log.Printf("Scheduler started; polling every %s", schedulerPollInterval)
	s.runOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			log.Println("Scheduler stopped")
			return
		case <-ticker.C:
			s.runOnce(ctx)
		}
	}
}

func (s *Scheduler) runOnce(ctx context.Context) {
	if err := s.failJobsWithFailedDependencies(ctx); err != nil {
		log.Printf("Scheduler could not fail dependency-blocked jobs: %v", err)
	}
	if err := s.recoverExpiredJobs(ctx); err != nil {
		log.Printf("Scheduler could not recover expired jobs: %v", err)
	}
	if err := s.enqueueDueJobs(ctx); err != nil {
		log.Printf("Scheduler could not enqueue due jobs: %v", err)
	}
	if err := s.publishOutbox(ctx); err != nil {
		log.Printf("Scheduler could not publish queued jobs: %v", err)
	}
}

func (s *Scheduler) failJobsWithFailedDependencies(ctx context.Context) error {
	_, err := s.db.Exec(ctx, `
		UPDATE jobs AS child
		SET status = 'failed', finished_at = CURRENT_TIMESTAMP,
		    last_error = 'a prerequisite job failed', updated_at = CURRENT_TIMESTAMP
		WHERE child.status = 'pending'
		  AND EXISTS (
			SELECT 1 FROM job_dependencies d JOIN jobs prerequisite ON prerequisite.id = d.depends_on_job_id
			WHERE d.job_id = child.id AND prerequisite.status IN ('failed')
		  )`)
	return err
}

// enqueueDueJobs changes pending jobs to queued and writes their dispatch event
// in the same PostgreSQL transaction. This prevents a database/Redis dual-write
// from silently losing a job.
func (s *Scheduler) enqueueDueJobs(ctx context.Context) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, `
		WITH due_jobs AS (
			SELECT id
			FROM jobs
			WHERE status = 'pending'
			  AND COALESCE(retry_at, run_at) <= CURRENT_TIMESTAMP
			  AND NOT EXISTS (
				SELECT 1 FROM job_dependencies d JOIN jobs prerequisite ON prerequisite.id = d.depends_on_job_id
				WHERE d.job_id = jobs.id AND prerequisite.status <> 'succeeded'
			  )
			ORDER BY COALESCE(retry_at, run_at), run_at, id
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE jobs AS j
		SET status = 'queued',
		    retry_at = NULL,
		    updated_at = CURRENT_TIMESTAMP
		FROM due_jobs
		WHERE j.id = due_jobs.id
		RETURNING j.id::text, j.run_at, j.attempts + 1
	`, maxJobsPerPoll)
	if err != nil {
		return err
	}

	var messages []QueueMessage
	for rows.Next() {
		var message QueueMessage
		if err := rows.Scan(&message.JobID, &message.ScheduledFor, &message.Attempt); err != nil {
			rows.Close()
			return err
		}
		messages = append(messages, message)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, message := range messages {
		if _, err := tx.Exec(ctx, `
			INSERT INTO job_outbox (job_id, scheduled_for, attempt)
			VALUES ($1::uuid, $2, $3)
		`, message.JobID, message.ScheduledFor, message.Attempt); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// publishOutbox appends unpublished events to a Redis Stream. Redis consumer
// groups retain unacknowledged messages so another worker can recover them.
func (s *Scheduler) publishOutbox(ctx context.Context) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, `
		SELECT id::text, job_id::text, scheduled_for, attempt
		FROM job_outbox
		WHERE published_at IS NULL
		ORDER BY created_at
		LIMIT $1
		FOR UPDATE SKIP LOCKED
	`, maxJobsPerPoll)
	if err != nil {
		return err
	}
	type outboxRow struct {
		ID      string
		Message QueueMessage
	}
	var batch []outboxRow
	for rows.Next() {
		var item outboxRow
		if err := rows.Scan(&item.ID, &item.Message.JobID, &item.Message.ScheduledFor, &item.Message.Attempt); err != nil {
			rows.Close()
			return err
		}
		batch = append(batch, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, item := range batch {
		encoded, err := json.Marshal(item.Message)
		if err != nil {
			return err
		}
		if err := s.queue.XAdd(ctx, &redis.XAddArgs{
			Stream: jobQueueStream,
			Values: map[string]any{"message": string(encoded)},
		}).Err(); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE job_outbox SET published_at = CURRENT_TIMESTAMP WHERE id::text = $1`, item.ID,
		); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *Scheduler) recoverExpiredJobs(ctx context.Context) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, `
		SELECT id::text, attempts, max_attempts
		FROM jobs
		WHERE status = 'running' AND lease_expires_at <= CURRENT_TIMESTAMP
		ORDER BY lease_expires_at
		LIMIT $1
		FOR UPDATE SKIP LOCKED
	`, maxJobsPerPoll)
	if err != nil {
		return err
	}
	type expiredJob struct {
		id          string
		attempts    int
		maxAttempts int
	}
	var expired []expiredJob
	for rows.Next() {
		var job expiredJob
		if err := rows.Scan(&job.id, &job.attempts, &job.maxAttempts); err != nil {
			rows.Close()
			return err
		}
		expired = append(expired, job)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, job := range expired {
		const message = "worker lease expired before the attempt completed"
		if _, err := tx.Exec(ctx, `
			UPDATE job_runs
			SET status = 'failed', finished_at = CURRENT_TIMESTAMP, error = $3
			WHERE job_id = $1::uuid AND attempt = $2 AND status = 'running'
		`, job.id, job.attempts, message); err != nil {
			return err
		}
		if job.attempts < job.maxAttempts {
			_, err = tx.Exec(ctx, `
				UPDATE jobs
				SET status = 'pending', retry_at = CURRENT_TIMESTAMP + ($2 * INTERVAL '1 second'),
				    lease_expires_at = NULL, finished_at = CURRENT_TIMESTAMP,
				    last_error = $3, updated_at = CURRENT_TIMESTAMP
				WHERE id::text = $1
			`, job.id, int64(retryDelay(job.attempts).Seconds()), message)
		} else {
			_, err = tx.Exec(ctx, `
				UPDATE jobs
				SET status = 'failed', retry_at = NULL, lease_expires_at = NULL,
				    finished_at = CURRENT_TIMESTAMP, last_error = $2,
				    updated_at = CURRENT_TIMESTAMP
				WHERE id::text = $1
			`, job.id, message)
		}
		if err != nil {
			return err
		}
		log.Printf("Recovered expired worker lease for job %s (attempt %d)", job.id, job.attempts)
	}
	return tx.Commit(ctx)
}

func retryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := time.Duration(float64(retryBaseDelay) * math.Pow(2, float64(attempt-1)))
	if delay > retryMaxDelay {
		return retryMaxDelay
	}
	return delay
}

func isNoRows(err error) bool {
	return errors.Is(err, pgx.ErrNoRows)
}
