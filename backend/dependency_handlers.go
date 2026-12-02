package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var uuidPattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type dependenciesRequest struct {
	DependsOnJobIDs []string `json:"depends_on_job_ids"`
}

func getDependenciesHandler(db *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		user := currentUser(r)
		var accessible bool
		if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM jobs WHERE id::text = $1 AND ($2 = 'admin' OR owner_id = $3::uuid))`, r.PathValue("id"), user.Role, user.ID).Scan(&accessible); err != nil {
			http.Error(w, "Could not load job dependencies", http.StatusInternalServerError)
			return
		}
		if !accessible {
			http.Error(w, "Job not found", http.StatusNotFound)
			return
		}
		rows, err := db.Query(ctx, `SELECT depends_on_job_id::text FROM job_dependencies WHERE job_id::text = $1 ORDER BY depends_on_job_id`, r.PathValue("id"))
		if err != nil {
			http.Error(w, "Could not load job dependencies", http.StatusInternalServerError)
			return
		}
		defer rows.Close()
		ids := make([]string, 0)
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				http.Error(w, "Could not load job dependencies", http.StatusInternalServerError)
				return
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			http.Error(w, "Could not load job dependencies", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, ids)
	}
}

func replaceDependenciesHandler(db *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		var request dependenciesRequest
		if err := decoder.Decode(&request); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
			http.Error(w, "Invalid JSON request", http.StatusBadRequest)
			return
		}
		if len(request.DependsOnJobIDs) > 50 {
			http.Error(w, "A job can depend on at most 50 jobs", http.StatusBadRequest)
			return
		}
		seen := make(map[string]struct{}, len(request.DependsOnJobIDs))
		childID := r.PathValue("id")
		for _, id := range request.DependsOnJobIDs {
			if !uuidPattern.MatchString(id) {
				http.Error(w, "Dependency IDs must be UUIDs", http.StatusBadRequest)
				return
			}
			if id == childID {
				http.Error(w, "A job cannot depend on itself", http.StatusBadRequest)
				return
			}
			if _, exists := seen[id]; exists {
				http.Error(w, "Dependency IDs must be unique", http.StatusBadRequest)
				return
			}
			seen[id] = struct{}{}
		}

		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		user := currentUser(r)
		tx, err := db.Begin(ctx)
		if err != nil {
			http.Error(w, "Could not update job dependencies", http.StatusInternalServerError)
			return
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(728391047)`); err != nil {
			http.Error(w, "Could not lock dependency graph", http.StatusInternalServerError)
			return
		}
		var childStatus, childSchedule string
		err = tx.QueryRow(ctx, `SELECT status, schedule_type FROM jobs WHERE id::text = $1 AND ($2 = 'admin' OR owner_id = $3::uuid) FOR UPDATE`, childID, user.Role, user.ID).Scan(&childStatus, &childSchedule)
		if err == pgx.ErrNoRows {
			http.Error(w, "Job not found", http.StatusNotFound)
			return
		}
		if err != nil {
			http.Error(w, "Could not load job", http.StatusInternalServerError)
			return
		}
		if childStatus != "pending" || childSchedule != "one_time" {
			http.Error(w, "Dependencies can only be changed for pending one-time jobs", http.StatusConflict)
			return
		}
		for _, id := range request.DependsOnJobIDs {
			var parentSchedule string
			err := tx.QueryRow(ctx, `SELECT schedule_type FROM jobs WHERE id::text = $1 AND ($2 = 'admin' OR owner_id = $3::uuid)`, id, user.Role, user.ID).Scan(&parentSchedule)
			if err == pgx.ErrNoRows {
				http.Error(w, "A prerequisite job was not found", http.StatusBadRequest)
				return
			}
			if err != nil {
				http.Error(w, "Could not validate prerequisite jobs", http.StatusInternalServerError)
				return
			}
			if parentSchedule != "one_time" {
				http.Error(w, "Prerequisite jobs must be one-time jobs", http.StatusBadRequest)
				return
			}
			var createsCycle bool
			if err := tx.QueryRow(ctx, `
				WITH RECURSIVE ancestors(id) AS (
					SELECT $1::uuid
					UNION
					SELECT d.depends_on_job_id FROM job_dependencies d JOIN ancestors a ON d.job_id = a.id
				)
				SELECT EXISTS (SELECT 1 FROM ancestors WHERE id = $2::uuid)`, id, childID).Scan(&createsCycle); err != nil {
				http.Error(w, "Could not validate dependency graph", http.StatusInternalServerError)
				return
			}
			if createsCycle {
				http.Error(w, "Dependencies cannot create a cycle", http.StatusBadRequest)
				return
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM job_dependencies WHERE job_id::text = $1`, childID); err != nil {
			http.Error(w, "Could not update job dependencies", http.StatusInternalServerError)
			return
		}
		for _, id := range request.DependsOnJobIDs {
			if _, err := tx.Exec(ctx, `INSERT INTO job_dependencies (job_id, depends_on_job_id) VALUES ($1::uuid, $2::uuid)`, childID, id); err != nil {
				http.Error(w, "Could not update job dependencies", http.StatusInternalServerError)
				return
			}
		}
		if err := tx.Commit(ctx); err != nil {
			http.Error(w, "Could not save job dependencies", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, request.DependsOnJobIDs)
	}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
