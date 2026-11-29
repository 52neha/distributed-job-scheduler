package main

import (
	"encoding/json"
	"time"
)

type Job struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Description  string          `json:"description,omitempty"`
	Status       string          `json:"status"`
	ScheduleType string          `json:"schedule_type"`
	Interval     *int            `json:"interval_seconds,omitempty"`
	Payload      json.RawMessage `json:"payload"`
	RunAt        time.Time       `json:"run_at"`
	RetryAt      *time.Time      `json:"retry_at,omitempty"`
	Attempts     int             `json:"attempts"`
	MaxAttempts  int             `json:"max_attempts"`
	StartedAt    *time.Time      `json:"started_at,omitempty"`
	FinishedAt   *time.Time      `json:"finished_at,omitempty"`
	LastError    *string         `json:"last_error,omitempty"`
	CreatedAt    time.Time       `json:"created_at"`
	UpdatedAt    time.Time       `json:"updated_at"`
}

type JobRun struct {
	ID           string     `json:"id"`
	JobID        string     `json:"job_id"`
	ScheduledFor time.Time  `json:"scheduled_for"`
	Attempt      int        `json:"attempt"`
	Status       string     `json:"status"`
	StartedAt    time.Time  `json:"started_at"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
	Output       *string    `json:"output,omitempty"`
	Error        *string    `json:"error,omitempty"`
}
