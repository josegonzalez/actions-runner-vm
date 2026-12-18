package api

import (
	"strings"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// runnerResponse is the JSON form of a runner. Fields without a value are left
// out. Keep it in sync with Runner in pkg/client.
type runnerResponse struct {
	ID             string    `json:"id"`
	Name           string    `json:"name"`
	PoolID         string    `json:"pool_id"`
	BackendType    string    `json:"backend_type"`
	InstanceID     string    `json:"instance_id,omitempty"`
	GitHubRunnerID int64     `json:"github_runner_id,omitempty"`
	State          string    `json:"state"`
	CurrentJobID   int64     `json:"current_job_id,omitempty"`
	ErrorMessage   string    `json:"error_message,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

func newRunnerResponse(r *runner.Runner) runnerResponse {
	return runnerResponse{
		ID:             r.ID,
		Name:           r.Name,
		PoolID:         r.PoolID,
		BackendType:    r.BackendType,
		InstanceID:     r.InstanceID,
		GitHubRunnerID: r.GitHubRunnerID,
		State:          string(r.State),
		CurrentJobID:   r.CurrentJobID,
		ErrorMessage:   r.ErrorMessage,
		CreatedAt:      r.CreatedAt,
		UpdatedAt:      r.UpdatedAt,
	}
}

// jobResponse is the JSON form of a job. Fields without a value are left out.
// Keep it in sync with Job in pkg/client.
type jobResponse struct {
	ID          int64     `json:"id"`
	GitHubJobID int64     `json:"github_job_id"`
	GitHubRunID int64     `json:"github_run_id,omitempty"`
	RunnerID    string    `json:"runner_id,omitempty"`
	PoolID      string    `json:"pool_id"`
	Repository  string    `json:"repository,omitempty"`
	Workflow    string    `json:"workflow,omitempty"`
	JobName     string    `json:"job_name,omitempty"`
	Labels      []string  `json:"labels,omitempty"`
	Status      string    `json:"status"`
	Result      string    `json:"result,omitempty"`
	QueuedAt    time.Time `json:"queued_at"`
	AssignedAt  time.Time `json:"assigned_at,omitzero"`
	StartedAt   time.Time `json:"started_at,omitzero"`
	CompletedAt time.Time `json:"completed_at,omitzero"`
}

func newJobResponse(j *store.Job) jobResponse {
	var labels []string
	if j.Labels.String != "" {
		labels = strings.Split(j.Labels.String, ",")
	}
	return jobResponse{
		ID:          j.ID,
		GitHubJobID: j.GitHubJobID,
		GitHubRunID: j.GitHubRunID.Int64,
		RunnerID:    j.RunnerID.String,
		PoolID:      j.PoolID,
		Repository:  j.Repository.String,
		Workflow:    j.WorkflowName.String,
		JobName:     j.JobName.String,
		Labels:      labels,
		Status:      j.Status,
		Result:      j.Result.String,
		QueuedAt:    j.QueuedAt,
		AssignedAt:  j.AssignedAt.Time,
		StartedAt:   j.StartedAt.Time,
		CompletedAt: j.CompletedAt.Time,
	}
}
