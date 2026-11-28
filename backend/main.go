package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"time"

	"github.com/52neha/distributed-job-scheduler/migrations"
)

type HealthResponse struct {
	Status  string `json:"status"`
	Service string `json:"service"`
	Message string `json:"message"`
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	w.Header().Set("Content-Type", "application/json")

	response := HealthResponse{
		Status:  "UP",
		Service: "distributed-job-scheduler",
		Message: "Backend is running successfully",
	}

	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Printf("Failed to encode health response: %v", err)
	}
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") == "http://localhost:5173" {
			w.Header().Set("Access-Control-Allow-Origin", "http://localhost:5173")
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		}

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func main() {
	db, err := connectDB()
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	migrationCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := migrations.Apply(migrationCtx, db); err != nil {
		log.Fatalf("Apply database migrations: %v", err)
	}

	scheduler := &Scheduler{db: db}
	go scheduler.Run(context.Background())

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", healthHandler)
	mux.HandleFunc("POST /api/v1/jobs", createJobHandler(db))
	mux.HandleFunc("GET /api/v1/jobs", listJobsHandler(db))
	mux.HandleFunc("GET /api/v1/jobs/{id}", getJobHandler(db))
	mux.HandleFunc("PATCH /api/v1/jobs/{id}", updateJobHandler(db))
	mux.HandleFunc("DELETE /api/v1/jobs/{id}", deleteJobHandler(db))

	server := &http.Server{
		Addr:    ":8080",
		Handler: corsMiddleware(mux),
	}

	log.Println("Scheduler API starting on http://localhost:8080")
	if err := server.ListenAndServe(); err != nil &&
		err != http.ErrServerClosed {
		log.Fatal(err)
	}
}
