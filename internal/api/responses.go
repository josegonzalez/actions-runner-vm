package api

import (
	"math"
	"strings"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// runnerResponse is the JSON form of a runner. Fields without a value are left
// out. GitHubRunnerID is the ID at any provider, and keeps its name for
// compatibility. Keep it in sync with Runner in pkg/client.
type runnerResponse struct {
	ID             string    `json:"id"`
	Name           string    `json:"name"`
	PoolID         string    `json:"pool_id"`
	BackendType    string    `json:"backend_type"`
	Provider       string    `json:"provider"`
	InstanceID     string    `json:"instance_id,omitempty"`
	GitHubRunnerID int64     `json:"github_runner_id,omitempty"`
	State          string    `json:"state"`
	CurrentJobID   int64     `json:"current_job_id,omitempty"`
	ErrorMessage   string    `json:"error_message,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	// KeptUntil is when the machine of a failed job is deleted. It is zero unless the
	// state is kept
	KeptUntil time.Time `json:"kept_until,omitzero"`
}

func newRunnerResponse(r *runner.Runner) runnerResponse {
	return runnerResponse{
		ID:             r.ID,
		Name:           r.Name,
		PoolID:         r.PoolID,
		BackendType:    r.BackendType,
		Provider:       r.Provider,
		InstanceID:     r.InstanceID,
		GitHubRunnerID: r.GitHubRunnerID,
		State:          string(r.State),
		CurrentJobID:   r.CurrentJobID,
		ErrorMessage:   r.ErrorMessage,
		CreatedAt:      r.CreatedAt,
		UpdatedAt:      r.UpdatedAt,
		KeptUntil:      r.KeptUntil,
	}
}

// jobResponse is the JSON form of a job. Fields without a value are left out.
// GitHubJobID and GitHubRunID are the IDs at any provider, and keep their names
// for compatibility. Keep it in sync with Job in pkg/client.
type jobResponse struct {
	ID          int64     `json:"id"`
	Provider    string    `json:"provider"`
	GitHubJobID int64     `json:"github_job_id"`
	GitHubRunID int64     `json:"github_run_id,omitempty"`
	RunURL      string    `json:"run_url,omitempty"`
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
	Resources   resources `json:"resources,omitzero"`
}

// resources is what a job used. Each number is left out if it is not known.
type resources struct {
	CPUSeconds   *float64 `json:"cpu_seconds,omitempty"`
	MemoryPeakMB *int64   `json:"memory_peak_mb,omitempty"`
	DiskUsedMB   *int64   `json:"disk_used_mb,omitempty"`
	DiskEndMB    *int64   `json:"disk_end_mb,omitempty"`
}

func newResources(u store.JobUsage) resources {
	r := resources{
		MemoryPeakMB: store.WholeMB(u.MemoryPeakBytes),
		DiskUsedMB:   store.WholeMB(u.DiskUsedBytes),
		DiskEndMB:    store.WholeMB(u.DiskEndBytes),
	}
	if u.CPUSeconds.Valid {
		// Whole microseconds first, since 312.4 is a little more as a float
		seconds := math.Ceil(math.Round(u.CPUSeconds.Float64*1e6)/1e5) / 10
		r.CPUSeconds = &seconds
	}
	return r
}

func newJobResponse(j *store.Job, runURL string) jobResponse {
	var labels []string
	if j.Labels.String != "" {
		labels = strings.Split(j.Labels.String, ",")
	}
	return jobResponse{
		ID:          j.ID,
		Provider:    j.Provider,
		GitHubJobID: j.GitHubJobID,
		GitHubRunID: j.GitHubRunID.Int64,
		RunURL:      runURL,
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
		Resources:   newResources(j.Usage),
	}
}

// TokenInfo is the JSON form of a listed token. It never has the token or its
// hash. Fields without a value are left out. Keep it in sync with TokenInfo in
// pkg/client.
type TokenInfo struct {
	ID         string    `json:"id"`
	Name       string    `json:"name,omitempty"`
	Scopes     []string  `json:"scopes"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at,omitzero"`
	ExpiresAt  time.Time `json:"expires_at,omitzero"`
	Revoked    bool      `json:"revoked"`
}

// NewTokenInfos returns the JSON form of tokens, which is never nil.
func NewTokenInfos(tokens []*store.Token) []TokenInfo {
	infos := make([]TokenInfo, 0, len(tokens))
	for _, t := range tokens {
		infos = append(infos, TokenInfo{
			ID:         t.ID,
			Name:       t.Name,
			Scopes:     t.Scopes,
			CreatedAt:  t.CreatedAt,
			LastUsedAt: t.LastUsedAt.Time,
			ExpiresAt:  t.ExpiresAt.Time,
			Revoked:    t.Revoked,
		})
	}
	return infos
}
