// Package github provides GitHub Actions integration.
package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// Listener implements long-polling for GitHub Actions jobs.
type Listener struct {
	client     *Client
	dispatcher types.JobDispatcher
	log        *logging.Logger
	stopCh     chan struct{}
	running    bool
	mu         sync.Mutex
	wg         sync.WaitGroup
}

// NewListener creates a new GitHub listener.
func NewListener(client *Client, d types.JobDispatcher, log *logging.Logger) *Listener {
	return &Listener{
		client:     client,
		dispatcher: d,
		log:        log,
		stopCh:     make(chan struct{}),
	}
}

// Start starts the listener.
func (l *Listener) Start(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.running {
		return nil
	}

	l.running = true
	l.wg.Add(1)
	go l.pollLoop(ctx)

	l.log.Info().Msg("GitHub listener started")
	return nil
}

// Stop stops the listener.
func (l *Listener) Stop() {
	l.mu.Lock()
	if !l.running {
		l.mu.Unlock()
		return
	}
	close(l.stopCh)
	l.running = false
	l.mu.Unlock()

	l.wg.Wait()
	l.log.Info().Msg("GitHub listener stopped")
}

func (l *Listener) pollLoop(ctx context.Context) {
	defer l.wg.Done()

	// Initial delay to let other components start
	time.Sleep(2 * time.Second)

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-l.stopCh:
			return
		case <-ticker.C:
			l.pollForJobs(ctx)
		}
	}
}

func (l *Listener) pollForJobs(ctx context.Context) {
	// Poll the Actions API for queued jobs
	// This is a simplified implementation - the actual Scale Set API
	// uses a different endpoint for long-polling

	l.log.Debug().Msg("Polling for jobs")

	// For now, we'll use the workflow runs API to check for queued jobs
	// In a production implementation, this would use the Scale Set API
	jobs, err := l.getQueuedJobs(ctx)
	if err != nil {
		l.log.Error().Err(err).Msg("Failed to poll for jobs")
		return
	}

	for _, job := range jobs {
		l.dispatcher.Dispatch(job)
	}
}

// WorkflowJob represents a workflow job from the GitHub API.
type WorkflowJob struct {
	ID          int64    `json:"id"`
	RunID       int64    `json:"run_id"`
	Status      string   `json:"status"`
	Conclusion  string   `json:"conclusion"`
	Name        string   `json:"name"`
	Labels      []string `json:"labels"`
	RunnerID    int64    `json:"runner_id"`
	RunnerName  string   `json:"runner_name"`
	WorkflowRef string   `json:"workflow_name"`
}

// WorkflowJobsResponse represents the response from the workflow jobs API.
type WorkflowJobsResponse struct {
	TotalCount   int            `json:"total_count"`
	WorkflowJobs []*WorkflowJob `json:"jobs"`
}

func (l *Listener) getQueuedJobs(ctx context.Context) ([]*types.Job, error) {
	// This is a simplified implementation
	// In production, we'd use the Scale Set API or webhook-based approach

	var jobs []*types.Job

	// Use the Actions API to list workflow runs
	// and their associated jobs that are in queued state

	// For now, return empty list - actual implementation would
	// call the GitHub API endpoint for queued jobs

	return jobs, nil
}

// HandleWebhook handles incoming webhook events (alternative to long-polling).
func (l *Listener) HandleWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Verify webhook signature
	// payload := github.ValidatePayload(r, []byte(l.webhookSecret))

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Failed to read body", http.StatusBadRequest)
		return
	}

	eventType := r.Header.Get("X-GitHub-Event")

	switch eventType {
	case "workflow_job":
		l.handleWorkflowJobEvent(body)
	default:
		l.log.Debug().Str("event", eventType).Msg("Ignoring webhook event")
	}

	w.WriteHeader(http.StatusOK)
}

func (l *Listener) handleWorkflowJobEvent(payload []byte) {
	var event struct {
		Action      string       `json:"action"`
		WorkflowJob *WorkflowJob `json:"workflow_job"`
		Repository  struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		Workflow struct {
			Name string `json:"name"`
		} `json:"workflow"`
	}

	if err := json.Unmarshal(payload, &event); err != nil {
		l.log.Error().Err(err).Msg("Failed to parse workflow_job event")
		return
	}

	switch event.Action {
	case "queued":
		// Check if this job matches our labels
		job := &types.Job{
			GitHubJobID:  event.WorkflowJob.ID,
			GitHubRunID:  event.WorkflowJob.RunID,
			Labels:       event.WorkflowJob.Labels,
			Repository:   event.Repository.FullName,
			WorkflowName: event.Workflow.Name,
			JobName:      event.WorkflowJob.Name,
		}

		// Generate JIT config for this job
		jitConfig, _, err := l.client.GenerateJITConfig(
			context.Background(),
			fmt.Sprintf("arvm-%d", event.WorkflowJob.ID),
			event.WorkflowJob.Labels,
			1, // Default runner group
		)
		if err != nil {
			l.log.Error().Err(err).Msg("Failed to generate JIT config")
			return
		}
		job.JITConfig = jitConfig

		l.dispatcher.Dispatch(job)

	case "completed":
		l.dispatcher.CompleteJob(event.WorkflowJob.ID)

	case "in_progress":
		l.log.Debug().Int64("job_id", event.WorkflowJob.ID).Msg("Job in progress")
	}
}
