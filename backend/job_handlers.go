package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type rowScanner interface {
	Scan(dest ...any) error
}

func scanJob(row rowScanner) (Job, error) {
	var job Job
	err := row.Scan(
		&job.ID,
		&job.Name,
		&job.Description,
		&job.Status,
		&job.ScheduleType,
		&job.Interval,
		&job.Payload,
		&job.RunAt,
		&job.RetryAt,
		&job.Attempts,
		&job.MaxAttempts,
		&job.StartedAt,
		&job.FinishedAt,
		&job.LastError,
		&job.CreatedAt,
		&job.UpdatedAt,
	)
	return job, err
}

const jobSelectColumns = `
	id::text,
	name,
	COALESCE(description, ''),
	status,
	schedule_type,
	interval_seconds,
	payload,
	run_at,
	retry_at,
	attempts,
	max_attempts,
	started_at,
	finished_at,
	last_error,
	created_at,
	updated_at
`

type CreateJobRequest struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	ScheduleType string          `json:"schedule_type"`
	Interval     *int            `json:"interval_seconds,omitempty"`
	Payload      json.RawMessage `json:"payload"`
	RunAt        *time.Time      `json:"run_at,omitempty"`
	MaxAttempts  int             `json:"max_attempts,omitempty"`
}

const (
	minJobIntervalSeconds = 60
	maxJobIntervalSeconds = 2592000
	defaultMaxAttempts    = 3
	maxAllowedAttempts    = 10
)

func validateInterval(interval *int) bool {
	return interval != nil && *interval >= minJobIntervalSeconds && *interval <= maxJobIntervalSeconds
}

func validateMaxAttempts(attempts int) bool {
	return attempts >= 1 && attempts <= maxAllowedAttempts
}

func createJobHandler(db *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)

		var request CreateJobRequest
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()

		if err := decoder.Decode(&request); err != nil {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			http.Error(w, "Request must contain one JSON object", http.StatusBadRequest)
			return
		}

		request.Name = strings.TrimSpace(request.Name)
		request.Description = strings.TrimSpace(request.Description)
		request.ScheduleType = strings.TrimSpace(request.ScheduleType)

		if request.Name == "" {
			http.Error(w, "Job name is required", http.StatusBadRequest)
			return
		}
		if utf8.RuneCountInString(request.Name) > 150 {
			http.Error(w, "Job name cannot exceed 150 characters", http.StatusBadRequest)
			return
		}

		if request.ScheduleType == "" {
			request.ScheduleType = "one_time"
		}
		if request.ScheduleType != "one_time" && request.ScheduleType != "recurring" {
			http.Error(w, "Invalid schedule_type", http.StatusBadRequest)
			return
		}
		if request.ScheduleType == "recurring" && !validateInterval(request.Interval) {
			http.Error(w, "Recurring jobs require interval_seconds between 60 and 2592000", http.StatusBadRequest)
			return
		}
		if request.ScheduleType == "one_time" && request.Interval != nil {
			http.Error(w, "interval_seconds is only valid for recurring jobs", http.StatusBadRequest)
			return
		}
		if request.MaxAttempts == 0 {
			request.MaxAttempts = defaultMaxAttempts
		}
		if !validateMaxAttempts(request.MaxAttempts) {
			http.Error(w, "max_attempts must be between 1 and 10", http.StatusBadRequest)
			return
		}

		if len(request.Payload) == 0 {
			request.Payload = json.RawMessage(`{}`)
		}
		if !json.Valid(request.Payload) {
			http.Error(w, "payload must be valid JSON", http.StatusBadRequest)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		job, err := scanJob(db.QueryRow(ctx, `
			INSERT INTO jobs (
				name, description, schedule_type, interval_seconds, payload, run_at, max_attempts, owner_id
			)
			VALUES ($1, NULLIF($2, ''), $3, $4, $5::jsonb, COALESCE($6::timestamptz, NOW()), $7, $8::uuid)
			RETURNING `+jobSelectColumns+`
		`,
			request.Name,
			request.Description,
			request.ScheduleType,
			request.Interval,
			string(request.Payload),
			request.RunAt,
			request.MaxAttempts,
			currentUser(r).ID,
		))
		if err != nil {
			log.Printf("Failed to create job: %v", err)
			http.Error(w, "Failed to create job", http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		if err := json.NewEncoder(w).Encode(job); err != nil {
			log.Printf("Failed to encode created job: %v", err)
		}
	}
}

func listJobsHandler(db *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		rows, err := db.Query(ctx, `
			SELECT `+jobSelectColumns+` FROM jobs
			WHERE $1 = 'admin' OR owner_id = $2::uuid
			ORDER BY created_at DESC
		`, currentUser(r).Role, currentUser(r).ID)
		if err != nil {
			log.Printf("Failed to retrieve jobs: %v", err)
			http.Error(w, "Failed to retrieve jobs", http.StatusInternalServerError)
			return
		}
		defer rows.Close()

		jobs := make([]Job, 0)
		for rows.Next() {
			job, err := scanJob(rows)
			if err != nil {
				log.Printf("Failed to scan job: %v", err)
				http.Error(w, "Failed to retrieve jobs", http.StatusInternalServerError)
				return
			}
			jobs = append(jobs, job)
		}

		if err := rows.Err(); err != nil {
			log.Printf("Error while reading jobs: %v", err)
			http.Error(w, "Failed to retrieve jobs", http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(jobs); err != nil {
			log.Printf("Failed to encode jobs: %v", err)
		}
	}
}

type UpdateJobRequest struct {
	Name         *string         `json:"name"`
	Description  *string         `json:"description"`
	ScheduleType *string         `json:"schedule_type"`
	Interval     *int            `json:"interval_seconds"`
	Payload      json.RawMessage `json:"payload"`
	RunAt        *time.Time      `json:"run_at"`
	MaxAttempts  *int            `json:"max_attempts"`
}

func getJobHandler(db *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		job, err := scanJob(db.QueryRow(ctx,
			`SELECT `+jobSelectColumns+` FROM jobs WHERE id::text = $1 AND ($2 = 'admin' OR owner_id = $3::uuid)`, r.PathValue("id"), currentUser(r).Role, currentUser(r).ID,
		))
		if err == pgx.ErrNoRows {
			http.Error(w, "Job not found", http.StatusNotFound)
			return
		}
		if err != nil {
			log.Printf("Failed to retrieve job: %v", err)
			http.Error(w, "Failed to retrieve job", http.StatusInternalServerError)
			return
		}

		writeJobJSON(w, job, http.StatusOK)
	}
}

func updateJobHandler(db *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var request UpdateJobRequest
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			http.Error(w, "Request must contain one JSON object", http.StatusBadRequest)
			return
		}
		if request.Name == nil && request.Description == nil && request.ScheduleType == nil &&
			request.Interval == nil && len(request.Payload) == 0 && request.RunAt == nil && request.MaxAttempts == nil {
			http.Error(w, "At least one job field must be provided", http.StatusBadRequest)
			return
		}

		var name, description any
		if request.Name != nil {
			trimmed := strings.TrimSpace(*request.Name)
			if trimmed == "" {
				http.Error(w, "Job name is required", http.StatusBadRequest)
				return
			}
			if utf8.RuneCountInString(trimmed) > 150 {
				http.Error(w, "Job name cannot exceed 150 characters", http.StatusBadRequest)
				return
			}
			name = trimmed
		}
		if request.Description != nil {
			trimmed := strings.TrimSpace(*request.Description)
			description = trimmed
		}
		if request.ScheduleType != nil {
			trimmed := strings.TrimSpace(*request.ScheduleType)
			if trimmed != "one_time" && trimmed != "recurring" {
				http.Error(w, "Invalid schedule_type", http.StatusBadRequest)
				return
			}
			request.ScheduleType = &trimmed
		}
		if request.Interval != nil && !validateInterval(request.Interval) {
			http.Error(w, "interval_seconds must be between 60 and 2592000", http.StatusBadRequest)
			return
		}
		if request.MaxAttempts != nil && !validateMaxAttempts(*request.MaxAttempts) {
			http.Error(w, "max_attempts must be between 1 and 10", http.StatusBadRequest)
			return
		}
		var payload any
		if len(request.Payload) != 0 {
			if !json.Valid(request.Payload) {
				http.Error(w, "payload must be valid JSON", http.StatusBadRequest)
				return
			}
			payload = string(request.Payload)
		}

		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		tx, err := db.Begin(ctx)
		if err != nil {
			http.Error(w, "Failed to update job", http.StatusInternalServerError)
			return
		}
		defer tx.Rollback(ctx)

		var currentStatus, currentScheduleType string
		var currentInterval *int
		var currentAttempts, currentMaxAttempts int
		err = tx.QueryRow(ctx, `
			SELECT status, schedule_type, interval_seconds, attempts, max_attempts
			FROM jobs WHERE id::text = $1 AND ($2 = 'admin' OR owner_id = $3::uuid) FOR UPDATE
		`, r.PathValue("id"), currentUser(r).Role, currentUser(r).ID).Scan(&currentStatus, &currentScheduleType, &currentInterval, &currentAttempts, &currentMaxAttempts)
		if err == pgx.ErrNoRows {
			http.Error(w, "Job not found", http.StatusNotFound)
			return
		}
		if err != nil {
			log.Printf("Failed to update job: %v", err)
			http.Error(w, "Failed to update job", http.StatusInternalServerError)
			return
		}
		if currentStatus == "running" || currentStatus == "queued" {
			http.Error(w, "A queued or running job cannot be edited", http.StatusConflict)
			return
		}

		scheduleType := currentScheduleType
		if request.ScheduleType != nil {
			scheduleType = *request.ScheduleType
		}
		interval := currentInterval
		if scheduleType == "one_time" {
			if request.Interval != nil {
				http.Error(w, "interval_seconds is only valid for recurring jobs", http.StatusBadRequest)
				return
			}
			interval = nil
		} else {
			if request.Interval != nil {
				interval = request.Interval
			} else if currentScheduleType != "recurring" {
				http.Error(w, "interval_seconds is required when switching to recurring", http.StatusBadRequest)
				return
			}
			if !validateInterval(interval) {
				http.Error(w, "Recurring jobs require interval_seconds between 60 and 2592000", http.StatusBadRequest)
				return
			}
		}
		maxAttempts := currentMaxAttempts
		if request.MaxAttempts != nil {
			maxAttempts = *request.MaxAttempts
		}
		reschedule := request.ScheduleType != nil || request.Interval != nil || request.RunAt != nil || len(request.Payload) != 0
		if maxAttempts < currentAttempts && !reschedule {
			http.Error(w, "max_attempts cannot be lower than attempts already used for this run", http.StatusBadRequest)
			return
		}

		job, err := scanJob(tx.QueryRow(ctx, `
			UPDATE jobs
			SET name = COALESCE($2, name),
			    description = CASE WHEN $3::text IS NULL THEN description ELSE NULLIF($3, '') END,
			    schedule_type = $4,
			    interval_seconds = $5,
			    payload = COALESCE($6::jsonb, payload),
			    run_at = COALESCE($7::timestamptz, run_at),
			    max_attempts = $8,
			    status = CASE WHEN $9 THEN 'pending' ELSE status END,
			    attempts = CASE WHEN $9 THEN 0 ELSE attempts END,
			    started_at = CASE WHEN $9 THEN NULL ELSE started_at END,
			    finished_at = CASE WHEN $9 THEN NULL ELSE finished_at END,
			    retry_at = CASE WHEN $9 THEN NULL ELSE retry_at END,
			    lease_expires_at = CASE WHEN $9 THEN NULL ELSE lease_expires_at END,
			    last_error = CASE WHEN $9 THEN NULL ELSE last_error END,
			    updated_at = CURRENT_TIMESTAMP
			WHERE id::text = $1 AND ($10 = 'admin' OR owner_id = $11::uuid)
			RETURNING `+jobSelectColumns,
			r.PathValue("id"), name, description, scheduleType, interval, payload,
			request.RunAt, maxAttempts, reschedule, currentUser(r).Role, currentUser(r).ID,
		))
		if err != nil {
			log.Printf("Failed to update job: %v", err)
			http.Error(w, "Failed to update job", http.StatusInternalServerError)
			return
		}
		if err := tx.Commit(ctx); err != nil {
			log.Printf("Failed to commit job update: %v", err)
			http.Error(w, "Failed to update job", http.StatusInternalServerError)
			return
		}

		writeJobJSON(w, job, http.StatusOK)
	}
}

func deleteJobHandler(db *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		tx, err := db.Begin(ctx)
		if err != nil {
			http.Error(w, "Failed to delete job", http.StatusInternalServerError)
			return
		}
		defer tx.Rollback(ctx)

		var status string
		err = tx.QueryRow(ctx,
			`SELECT status FROM jobs WHERE id::text = $1 AND ($2 = 'admin' OR owner_id = $3::uuid) FOR UPDATE`, r.PathValue("id"), currentUser(r).Role, currentUser(r).ID,
		).Scan(&status)
		if err == pgx.ErrNoRows {
			http.Error(w, "Job not found", http.StatusNotFound)
			return
		}
		if err != nil {
			log.Printf("Failed to delete job: %v", err)
			http.Error(w, "Failed to delete job", http.StatusInternalServerError)
			return
		}
		if status == "running" || status == "queued" {
			http.Error(w, "A queued or running job cannot be deleted", http.StatusConflict)
			return
		}
		if _, err := tx.Exec(ctx, `DELETE FROM jobs WHERE id::text = $1 AND ($2 = 'admin' OR owner_id = $3::uuid)`, r.PathValue("id"), currentUser(r).Role, currentUser(r).ID); err != nil {
			log.Printf("Failed to delete job: %v", err)
			http.Error(w, "Failed to delete job", http.StatusInternalServerError)
			return
		}
		if err := tx.Commit(ctx); err != nil {
			log.Printf("Failed to commit job deletion: %v", err)
			http.Error(w, "Failed to delete job", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func listJobRunsHandler(db *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		rows, err := db.Query(ctx, `
			SELECT r.id::text, r.job_id::text, r.scheduled_for, r.attempt, r.status,
			       r.started_at, r.finished_at, r.output, r.error
			FROM job_runs r JOIN jobs j ON j.id = r.job_id
			WHERE r.job_id::text = $1 AND ($2 = 'admin' OR j.owner_id = $3::uuid)
			ORDER BY r.started_at DESC
			LIMIT 100
		`, r.PathValue("id"), currentUser(r).Role, currentUser(r).ID)
		if err != nil {
			log.Printf("Failed to retrieve job history: %v", err)
			http.Error(w, "Failed to retrieve job history", http.StatusInternalServerError)
			return
		}
		defer rows.Close()

		runs := make([]JobRun, 0)
		for rows.Next() {
			var run JobRun
			if err := rows.Scan(
				&run.ID, &run.JobID, &run.ScheduledFor, &run.Attempt, &run.Status,
				&run.StartedAt, &run.FinishedAt, &run.Output, &run.Error,
			); err != nil {
				log.Printf("Failed to scan job history: %v", err)
				http.Error(w, "Failed to retrieve job history", http.StatusInternalServerError)
				return
			}
			runs = append(runs, run)
		}
		if err := rows.Err(); err != nil {
			log.Printf("Failed while reading job history: %v", err)
			http.Error(w, "Failed to retrieve job history", http.StatusInternalServerError)
			return
		}
		if len(runs) == 0 {
			var exists bool
			if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM jobs WHERE id::text = $1 AND ($2 = 'admin' OR owner_id = $3::uuid))`, r.PathValue("id"), currentUser(r).Role, currentUser(r).ID).Scan(&exists); err != nil {
				http.Error(w, "Failed to retrieve job history", http.StatusInternalServerError)
				return
			}
			if !exists {
				http.Error(w, "Job not found", http.StatusNotFound)
				return
			}
		}

		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(runs); err != nil {
			log.Printf("Failed to encode job history: %v", err)
		}
	}
}

func writeJobJSON(w http.ResponseWriter, job Job, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(job); err != nil {
		log.Printf("Failed to encode job: %v", err)
	}
}
