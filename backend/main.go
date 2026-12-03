package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/52neha/distributed-job-scheduler/migrations"
	"github.com/redis/go-redis/v9"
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
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
			w.Header().Set("Access-Control-Allow-Credentials", "true")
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

	redisAddr := os.Getenv("REDIS_ADDR")
	if redisAddr == "" {
		redisAddr = "localhost:6379"
	}
	queue := redis.NewClient(&redis.Options{Addr: redisAddr, Password: os.Getenv("REDIS_PASSWORD")})
	defer queue.Close()
	redisCtx, redisCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := queue.Ping(redisCtx).Err(); err != nil {
		redisCancel()
		log.Fatalf("Connect to Redis at %s: %v", redisAddr, err)
	}
	redisCancel()

	migrationCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := migrations.Apply(migrationCtx, db); err != nil {
		log.Fatalf("Apply database migrations: %v", err)
	}

	if err := ensureWorkerGroup(context.Background(), queue); err != nil {
		log.Fatalf("Create Redis worker group: %v", err)
	}
	workerCount, err := configuredWorkerCount()
	if err != nil {
		log.Fatal(err)
	}
	serviceCtx, stopServices := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopServices()

	scheduler := &Scheduler{db: db, queue: queue}
	go scheduler.Run(serviceCtx)
	for workerIndex := 0; workerIndex < workerCount; workerIndex++ {
		consumer := fmt.Sprintf("worker-%d-%d", os.Getpid(), workerIndex+1)
		worker := &Worker{db: db, queue: queue, consumer: consumer, processID: os.Getpid()}
		go worker.Run(serviceCtx)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", healthHandler)
	mux.HandleFunc("POST /api/auth/register", registerHandler(db))
	mux.HandleFunc("POST /api/auth/login", loginHandler(db))
	mux.HandleFunc("POST /api/auth/logout", logoutHandler(db))
	mux.Handle("GET /api/auth/me", authMiddleware(db, http.HandlerFunc(meHandler)))
	protect := func(handler http.HandlerFunc) http.Handler { return authMiddleware(db, handler) }
	mux.Handle("GET /api/v1/workers", authMiddleware(db, requireRole("admin", http.HandlerFunc(listWorkersHandler(db)))))
	mux.Handle("POST /api/v1/jobs", protect(createJobHandler(db)))
	mux.Handle("GET /api/v1/jobs", protect(listJobsHandler(db)))
	mux.Handle("GET /api/v1/jobs/{id}", protect(getJobHandler(db)))
	mux.Handle("PATCH /api/v1/jobs/{id}", protect(updateJobHandler(db)))
	mux.Handle("DELETE /api/v1/jobs/{id}", protect(deleteJobHandler(db)))
	mux.Handle("GET /api/v1/jobs/{id}/runs", protect(listJobRunsHandler(db)))
	mux.Handle("GET /api/v1/jobs/{id}/dependencies", protect(getDependenciesHandler(db)))
	mux.Handle("PUT /api/v1/jobs/{id}/dependencies", protect(replaceDependenciesHandler(db)))

	server := &http.Server{
		Addr:    ":8080",
		Handler: corsMiddleware(mux),
	}

	log.Println("Scheduler API starting on http://localhost:8080")
	serverErr := make(chan error, 1)
	go func() { serverErr <- server.ListenAndServe() }()
	select {
	case <-serviceCtx.Done():
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelShutdown()
		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Printf("HTTP server shutdown: %v", err)
		}
		<-serverErr
	case err := <-serverErr:
		if err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTP server: %v", err)
		}
	}
}

func configuredWorkerCount() (int, error) {
	value := os.Getenv("WORKER_CONCURRENCY")
	if value == "" {
		return 3, nil
	}
	count, err := strconv.Atoi(value)
	if err != nil || count < 1 || count > 32 {
		return 0, fmt.Errorf("WORKER_CONCURRENCY must be between 1 and 32")
	}
	return count, nil
}
