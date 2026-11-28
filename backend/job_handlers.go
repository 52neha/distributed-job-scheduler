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
		&job.Payload,
		&job.RunAt,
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
	payload,
	run_at,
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
	Payload      json.RawMessage `json:"payload"`
	RunAt        *time.Time      `json:"run_at,omitempty"`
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

		if len(request.Payload) == 0 {
			request.Payload = json.RawMessage(`{}`)
		}
		if !json.Valid(request.Payload) {
			http.Error(w, "payload must be valid JSON", http.StatusBadRequest)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		var job Job
		err := db.QueryRow(ctx, `
			INSERT INTO jobs (
				name, description, schedule_type, payload, run_at
			)
			VALUES ($1, NULLIF($2, ''), $3, $4::jsonb, COALESCE($5::timestamptz, NOW()))
			RETURNING `+jobSelectColumns+`
		`,
			request.Name,
			request.Description,
			request.ScheduleType,
			string(request.Payload),
			request.RunAt,
		).Scan(
			&job.ID, &job.Name, &job.Description, &job.Status, &job.ScheduleType,
			&job.Payload, &job.RunAt, &job.Attempts, &job.MaxAttempts,
			&job.StartedAt, &job.FinishedAt, &job.LastError, &job.CreatedAt, &job.UpdatedAt,
		)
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
			ORDER BY created_at DESC
		`)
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
	Payload      json.RawMessage `json:"payload"`
	RunAt        *time.Time      `json:"run_at"`
}

func getJobHandler(db *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		job, err := scanJob(db.QueryRow(ctx,
			`SELECT `+jobSelectColumns+` FROM jobs WHERE id::text = $1`, r.PathValue("id"),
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
			len(request.Payload) == 0 && request.RunAt == nil {
			http.Error(w, "At least one job field must be provided", http.StatusBadRequest)
			return
		}

		var name, description, scheduleType any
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
			scheduleType = trimmed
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
		job, err := scanJob(db.QueryRow(ctx, `
			UPDATE jobs
			SET name = COALESCE($2, name),
			    description = CASE WHEN $3::text IS NULL THEN description ELSE NULLIF($3, '') END,
			    schedule_type = COALESCE($4, schedule_type),
			    payload = COALESCE($5::jsonb, payload),
			    run_at = COALESCE($6::timestamptz, run_at),
			    updated_at = CURRENT_TIMESTAMP
			WHERE id::text = $1
			RETURNING `+jobSelectColumns,
			r.PathValue("id"), name, description, scheduleType, payload, request.RunAt,
		))
		if err == pgx.ErrNoRows {
			http.Error(w, "Job not found", http.StatusNotFound)
			return
		}
		if err != nil {
			log.Printf("Failed to update job: %v", err)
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

		var id string
		err := db.QueryRow(ctx,
			`DELETE FROM jobs WHERE id::text = $1 RETURNING id::text`, r.PathValue("id"),
		).Scan(&id)
		if err == pgx.ErrNoRows {
			http.Error(w, "Job not found", http.StatusNotFound)
			return
		}
		if err != nil {
			log.Printf("Failed to delete job: %v", err)
			http.Error(w, "Failed to delete job", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func writeJobJSON(w http.ResponseWriter, job Job, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(job); err != nil {
		log.Printf("Failed to encode job: %v", err)
	}
}
