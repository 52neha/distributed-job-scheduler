package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

const (
	jobExecutionTimeout     = 30 * time.Second
	streamReadBlock         = 2 * time.Second
	streamClaimBatch        = int64(10)
	workerHeartbeatInterval = 5 * time.Second
)

type Worker struct {
	db           *pgxpool.Pool
	queue        *redis.Client
	consumer     string
	processID    int
	mu           sync.RWMutex
	hostname     string
	status       string
	currentJobID string
	startedAt    time.Time
}

type logJobPayload struct {
	Message string `json:"message"`
}

type sumJobPayload struct {
	Values []float64 `json:"values"`
}

type delayJobPayload struct {
	Seconds int `json:"seconds"`
}

func ensureWorkerGroup(ctx context.Context, queue *redis.Client) error {
	err := queue.XGroupCreateMkStream(ctx, jobQueueStream, jobWorkerGroup, "0").Err()
	if err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
		return err
	}
	return nil
}

func (w *Worker) Run(ctx context.Context) {
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		hostname = "unknown"
	}
	w.mu.Lock()
	w.hostname = hostname
	if w.processID == 0 {
		w.processID = os.Getpid()
	}
	w.status = "idle"
	w.currentJobID = ""
	w.startedAt = time.Now().UTC()
	w.mu.Unlock()
	w.writeHeartbeat(ctx)
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		ticker := time.NewTicker(workerHeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				w.writeHeartbeat(ctx)
			}
		}
	}()
	log.Printf("Worker %s started", w.consumer)
	for ctx.Err() == nil {
		if err := w.reclaimPending(ctx); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("Worker %s could not reclaim pending messages: %v", w.consumer, err)
		}

		streams, err := w.queue.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group:    jobWorkerGroup,
			Consumer: w.consumer,
			Streams:  []string{jobQueueStream, ">"},
			Count:    1,
			Block:    streamReadBlock,
		}).Result()
		if errors.Is(err, redis.Nil) || errors.Is(err, context.DeadlineExceeded) {
			continue
		}
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				log.Printf("Worker %s could not read Redis stream: %v", w.consumer, err)
				time.Sleep(time.Second)
			}
			continue
		}
		for _, stream := range streams {
			for _, message := range stream.Messages {
				w.processMessage(ctx, message)
			}
		}
	}
	<-heartbeatDone
	w.setState("stopped", "")
	stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	w.writeHeartbeat(stopCtx)
	log.Printf("Worker %s stopped", w.consumer)
}

func (w *Worker) setState(status, jobID string) {
	w.mu.Lock()
	w.status = status
	w.currentJobID = jobID
	w.mu.Unlock()
}

func (w *Worker) writeHeartbeat(ctx context.Context) {
	w.mu.RLock()
	hostname, processID, status, jobID, startedAt := w.hostname, w.processID, w.status, w.currentJobID, w.startedAt
	w.mu.RUnlock()
	_, err := w.db.Exec(ctx, `
		INSERT INTO worker_heartbeats (worker_id, hostname, process_id, status, current_job_id, started_at, last_seen_at)
		VALUES ($1, $2, $3, $4, NULLIF($5, '')::uuid, $6, CURRENT_TIMESTAMP)
		ON CONFLICT (worker_id) DO UPDATE SET hostname = EXCLUDED.hostname,
		 process_id = EXCLUDED.process_id, status = EXCLUDED.status,
		 current_job_id = EXCLUDED.current_job_id, started_at = EXCLUDED.started_at,
		 last_seen_at = CURRENT_TIMESTAMP`, w.consumer, hostname, processID, status, jobID, startedAt)
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("Worker %s could not update heartbeat: %v", w.consumer, err)
	}
}

func (w *Worker) reclaimPending(ctx context.Context) error {
	messages, _, err := w.queue.XAutoClaim(ctx, &redis.XAutoClaimArgs{
		Stream:   jobQueueStream,
		Group:    jobWorkerGroup,
		Consumer: w.consumer,
		MinIdle:  workerLeaseDuration,
		Start:    "0-0",
		Count:    streamClaimBatch,
	}).Result()
	if err != nil {
		return err
	}
	for _, message := range messages {
		w.processMessage(ctx, message)
	}
	return nil
}

func (w *Worker) processMessage(ctx context.Context, message redis.XMessage) {
	value, ok := message.Values["message"].(string)
	if !ok {
		log.Printf("Worker %s discarded malformed queue message %s", w.consumer, message.ID)
		w.ack(ctx, message.ID)
		return
	}
	var queued QueueMessage
	if err := json.Unmarshal([]byte(value), &queued); err != nil || queued.JobID == "" || queued.Attempt < 1 {
		log.Printf("Worker %s discarded invalid queue message %s", w.consumer, message.ID)
		w.ack(ctx, message.ID)
		return
	}

	job, claimed, err := w.startAttempt(ctx, queued)
	if err != nil {
		log.Printf("Worker %s could not claim job %s: %v", w.consumer, queued.JobID, err)
		return
	}
	if !claimed {
		// Duplicate or stale deliveries are safe to acknowledge.
		w.ack(ctx, message.ID)
		return
	}
	w.setState("running", job.ID)
	w.writeHeartbeat(ctx)
	defer func() {
		w.setState("idle", "")
		if ctx.Err() == nil {
			w.writeHeartbeat(ctx)
		}
	}()

	executionCtx, cancel := context.WithTimeout(ctx, jobExecutionTimeout)
	output, runErr := executeJob(executionCtx, job)
	cancel()
	if err := w.finishAttempt(ctx, queued, output, runErr); err != nil {
		log.Printf("Worker %s could not record job %s result: %v", w.consumer, job.ID, err)
		return
	}
	w.ack(ctx, message.ID)
}

func (w *Worker) startAttempt(ctx context.Context, queued QueueMessage) (Job, bool, error) {
	tx, err := w.db.Begin(ctx)
	if err != nil {
		return Job{}, false, err
	}
	defer tx.Rollback(ctx)

	job, err := scanJob(tx.QueryRow(ctx, `
		UPDATE jobs
		SET status = 'running', attempts = $3, started_at = CURRENT_TIMESTAMP,
		    finished_at = NULL, lease_expires_at = CURRENT_TIMESTAMP + ($4 * INTERVAL '1 second'),
		    retry_at = NULL, last_error = NULL, updated_at = CURRENT_TIMESTAMP
		WHERE id::text = $1 AND status = 'queued' AND run_at = $2
		  AND attempts + 1 = $3
		RETURNING `+jobSelectColumns,
		queued.JobID, queued.ScheduledFor, queued.Attempt, int64(workerLeaseDuration.Seconds()),
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return Job{}, false, nil
	}
	if err != nil {
		return Job{}, false, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO job_runs (job_id, scheduled_for, attempt, status, started_at)
		VALUES ($1::uuid, $2, $3, 'running', CURRENT_TIMESTAMP)
	`, queued.JobID, queued.ScheduledFor, queued.Attempt); err != nil {
		return Job{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Job{}, false, err
	}
	return job, true, nil
}

func executeJob(ctx context.Context, job Job) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var envelope struct {
		Type string `json:"type"`
	}
	if len(job.Payload) > 0 {
		if err := json.Unmarshal(job.Payload, &envelope); err != nil {
			return "", errors.New("job payload must be a JSON object")
		}
	}
	if envelope.Type == "" {
		envelope.Type = "log"
	}

	handlers := map[string]func(context.Context, Job) (string, error){
		"log":   executeLogJob,
		"sum":   executeSumJob,
		"delay": executeDelayJob,
	}
	handler, ok := handlers[envelope.Type]
	if !ok {
		return "", fmt.Errorf("unsupported job type: %s", envelope.Type)
	}
	return handler(ctx, job)
}

func executeLogJob(ctx context.Context, job Job) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var payload logJobPayload
	if len(job.Payload) > 0 {
		if err := json.Unmarshal(job.Payload, &payload); err != nil {
			return "", errors.New("log payload must be a JSON object")
		}
	}
	if len(payload.Message) > 4096 {
		return "", errors.New("log message cannot exceed 4096 characters")
	}
	if payload.Message == "" {
		payload.Message = "Log task completed"
	}
	log.Printf("Job %s (%q): %s", job.ID, job.Name, payload.Message)
	return payload.Message, nil
}

func executeSumJob(ctx context.Context, job Job) (string, error) {
	var payload sumJobPayload
	if err := json.Unmarshal(job.Payload, &payload); err != nil {
		return "", errors.New("sum payload must be a JSON object")
	}
	if len(payload.Values) == 0 || len(payload.Values) > 10000 {
		return "", errors.New("sum requires between 1 and 10000 numeric values")
	}
	var total float64
	for _, value := range payload.Values {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		total += value
		if math.IsInf(total, 0) || math.IsNaN(total) {
			return "", errors.New("sum result is outside the supported numeric range")
		}
	}
	output := strconv.FormatFloat(total, 'f', -1, 64)
	log.Printf("Job %s (%q) calculated sum: %s", job.ID, job.Name, output)
	return output, nil
}

func executeDelayJob(ctx context.Context, job Job) (string, error) {
	var payload delayJobPayload
	if err := json.Unmarshal(job.Payload, &payload); err != nil {
		return "", errors.New("delay payload must be a JSON object")
	}
	if payload.Seconds < 0 || payload.Seconds > 25 {
		return "", errors.New("delay seconds must be between 0 and 25")
	}
	timer := time.NewTimer(time.Duration(payload.Seconds) * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-timer.C:
		output := fmt.Sprintf("Completed after %d seconds", payload.Seconds)
		log.Printf("Job %s (%q): %s", job.ID, job.Name, output)
		return output, nil
	}
}

func (w *Worker) finishAttempt(ctx context.Context, queued QueueMessage, output string, runErr error) error {
	tx, err := w.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	job, err := scanJob(tx.QueryRow(ctx, `
		SELECT `+jobSelectColumns+` FROM jobs WHERE id::text = $1 FOR UPDATE
	`, queued.JobID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if job.Status != "running" || job.Attempts != queued.Attempt || !job.RunAt.Equal(queued.ScheduledFor) {
		return nil
	}

	var errorText any
	if runErr != nil {
		errorText = runErr.Error()
	}
	status := "succeeded"
	if runErr != nil {
		status = "failed"
	}
	if _, err := tx.Exec(ctx, `
		UPDATE job_runs
		SET status = $4, finished_at = CURRENT_TIMESTAMP, output = NULLIF($5, ''), error = $6
		WHERE job_id::text = $1 AND scheduled_for = $2 AND attempt = $3 AND status = 'running'
	`, queued.JobID, queued.ScheduledFor, queued.Attempt, status, output, errorText); err != nil {
		return err
	}

	if runErr != nil {
		message := runErr.Error()
		if job.Attempts < job.MaxAttempts {
			_, err = tx.Exec(ctx, `
				UPDATE jobs
				SET status = 'pending', retry_at = CURRENT_TIMESTAMP + ($2 * INTERVAL '1 second'),
				    lease_expires_at = NULL, finished_at = CURRENT_TIMESTAMP, last_error = $3,
				    updated_at = CURRENT_TIMESTAMP
				WHERE id::text = $1
			`, queued.JobID, int64(retryDelay(job.Attempts).Seconds()), message)
		} else {
			_, err = tx.Exec(ctx, `
				UPDATE jobs
				SET status = 'failed', retry_at = NULL, lease_expires_at = NULL,
				    finished_at = CURRENT_TIMESTAMP, last_error = $2, updated_at = CURRENT_TIMESTAMP
				WHERE id::text = $1
			`, queued.JobID, message)
		}
		if err != nil {
			return err
		}
		log.Printf("Job %s attempt %d failed: %v", queued.JobID, queued.Attempt, runErr)
		return tx.Commit(ctx)
	}

	if job.ScheduleType == "recurring" && job.Interval != nil {
		var databaseNow time.Time
		if err := tx.QueryRow(ctx, `SELECT CURRENT_TIMESTAMP`).Scan(&databaseNow); err != nil {
			return err
		}
		interval := time.Duration(*job.Interval) * time.Second
		nextRun := queued.ScheduledFor.Add(interval)
		if !nextRun.After(databaseNow) {
			missed := databaseNow.Sub(nextRun)/interval + 1
			nextRun = nextRun.Add(missed * interval)
		}
		_, err = tx.Exec(ctx, `
			UPDATE jobs
			SET status = 'pending', run_at = $2, attempts = 0, retry_at = NULL,
			    lease_expires_at = NULL, finished_at = CURRENT_TIMESTAMP, last_error = NULL,
			    updated_at = CURRENT_TIMESTAMP
			WHERE id::text = $1
		`, queued.JobID, nextRun)
	} else {
		_, err = tx.Exec(ctx, `
			UPDATE jobs
			SET status = 'succeeded', retry_at = NULL, lease_expires_at = NULL,
			    finished_at = CURRENT_TIMESTAMP, last_error = NULL, updated_at = CURRENT_TIMESTAMP
			WHERE id::text = $1
		`, queued.JobID)
	}
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (w *Worker) ack(ctx context.Context, messageID string) {
	if err := w.queue.XAck(ctx, jobQueueStream, jobWorkerGroup, messageID).Err(); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("Worker %s could not acknowledge message %s: %v", w.consumer, messageID, err)
	}
}
