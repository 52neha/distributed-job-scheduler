package main

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type WorkerInfo struct {
	WorkerID     string    `json:"worker_id"`
	Hostname     string    `json:"hostname"`
	ProcessID    int       `json:"process_id"`
	Status       string    `json:"status"`
	CurrentJobID *string   `json:"current_job_id,omitempty"`
	StartedAt    time.Time `json:"started_at"`
	LastSeenAt   time.Time `json:"last_seen_at"`
}

func listWorkersHandler(db *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		rows, err := db.Query(ctx, `
			SELECT worker_id, hostname, process_id,
			 CASE WHEN status = 'stopped' THEN 'stopped'
			      WHEN last_seen_at < CURRENT_TIMESTAMP - INTERVAL '15 seconds' THEN 'stale'
			      ELSE status END,
			 current_job_id::text, started_at, last_seen_at
			FROM worker_heartbeats ORDER BY last_seen_at DESC LIMIT 100`)
		if err != nil {
			http.Error(w, "Could not load workers", http.StatusInternalServerError)
			return
		}
		defer rows.Close()
		workers := make([]WorkerInfo, 0)
		for rows.Next() {
			var worker WorkerInfo
			if err := rows.Scan(&worker.WorkerID, &worker.Hostname, &worker.ProcessID, &worker.Status, &worker.CurrentJobID, &worker.StartedAt, &worker.LastSeenAt); err != nil {
				http.Error(w, "Could not load workers", http.StatusInternalServerError)
				return
			}
			workers = append(workers, worker)
		}
		if err := rows.Err(); err != nil {
			http.Error(w, "Could not load workers", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(workers); err != nil {
			return
		}
	}
}
