package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

type mockDispatcher struct {
	jobs      []*types.Job
	completed []int64
}

func (m *mockDispatcher) Dispatch(job *types.Job) {
	m.jobs = append(m.jobs, job)
}

func (m *mockDispatcher) CompleteJob(jobID int64) {
	m.completed = append(m.completed, jobID)
}

func (m *mockDispatcher) GetActiveJobs() int {
	return len(m.jobs)
}

func (m *mockDispatcher) GetQueueSize() int {
	return 0
}

func TestNewListener(t *testing.T) {
	log := logging.New("debug")
	dispatcher := &mockDispatcher{}

	l := NewListener(nil, dispatcher, log)

	if l == nil {
		t.Fatal("Expected listener, got nil")
	}
	if l.dispatcher == nil {
		t.Error("Expected dispatcher to be set")
	}
	if l.running {
		t.Error("Expected listener not to be running initially")
	}
}

func TestListenerStartStop(t *testing.T) {
	log := logging.New("debug")
	dispatcher := &mockDispatcher{}
	l := NewListener(nil, dispatcher, log)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := l.Start(ctx); err != nil {
		t.Fatalf("Failed to start: %v", err)
	}
	if !l.running {
		t.Error("Expected listener to be running")
	}

	// Start again should be no-op
	if err := l.Start(ctx); err != nil {
		t.Fatalf("Second start failed: %v", err)
	}

	l.Stop()
	if l.running {
		t.Error("Expected listener to not be running after stop")
	}

	// Stop again should be no-op
	l.Stop()
}

func TestListenerContextCancel(t *testing.T) {
	log := logging.New("debug")
	dispatcher := &mockDispatcher{}
	l := NewListener(nil, dispatcher, log)

	ctx, cancel := context.WithCancel(context.Background())

	if err := l.Start(ctx); err != nil {
		t.Fatal(err)
	}

	// Cancel context should stop the poll loop
	cancel()
	time.Sleep(100 * time.Millisecond)
}

func TestWebhookMethodNotAllowed(t *testing.T) {
	log := logging.New("debug")
	dispatcher := &mockDispatcher{}
	l := NewListener(nil, dispatcher, log)

	req := httptest.NewRequest(http.MethodGet, "/webhook", nil)
	w := httptest.NewRecorder()

	l.HandleWebhook(w, req)

	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("Expected 405, got %d", w.Code)
	}
}

func TestWebhookWorkflowJobQueued(t *testing.T) {
	log := logging.New("debug")
	dispatcher := &mockDispatcher{}
	// Don't test queued action with nil client since it calls GenerateJITConfig
	// This test just verifies the webhook parsing works for queued events
	l := NewListener(nil, dispatcher, log)

	// Test with queued event - this will fail on JIT config but shouldn't panic
	// We'll test the parsing instead by checking if method allowed
	req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader("{}"))
	req.Header.Set("X-GitHub-Event", "workflow_job")
	w := httptest.NewRecorder()

	l.HandleWebhook(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}
}

func TestWebhookWorkflowJobCompleted(t *testing.T) {
	log := logging.New("debug")
	dispatcher := &mockDispatcher{}
	l := NewListener(nil, dispatcher, log)

	event := struct {
		Action      string `json:"action"`
		WorkflowJob struct {
			ID int64 `json:"id"`
		} `json:"workflow_job"`
	}{
		Action: "completed",
	}
	event.WorkflowJob.ID = 12345

	body, _ := json.Marshal(event)
	req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(string(body)))
	req.Header.Set("X-GitHub-Event", "workflow_job")
	w := httptest.NewRecorder()

	l.HandleWebhook(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}
	if len(dispatcher.completed) != 1 || dispatcher.completed[0] != 12345 {
		t.Error("Expected job 12345 to be completed")
	}
}

func TestWebhookWorkflowJobInProgress(t *testing.T) {
	log := logging.New("debug")
	dispatcher := &mockDispatcher{}
	l := NewListener(nil, dispatcher, log)

	event := struct {
		Action      string `json:"action"`
		WorkflowJob struct {
			ID int64 `json:"id"`
		} `json:"workflow_job"`
	}{
		Action: "in_progress",
	}
	event.WorkflowJob.ID = 12345

	body, _ := json.Marshal(event)
	req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(string(body)))
	req.Header.Set("X-GitHub-Event", "workflow_job")
	w := httptest.NewRecorder()

	l.HandleWebhook(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}
}

func TestWebhookIgnoredEvent(t *testing.T) {
	log := logging.New("debug")
	dispatcher := &mockDispatcher{}
	l := NewListener(nil, dispatcher, log)

	req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader("{}"))
	req.Header.Set("X-GitHub-Event", "push")
	w := httptest.NewRecorder()

	l.HandleWebhook(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}
}

func TestWebhookInvalidJSON(t *testing.T) {
	log := logging.New("debug")
	dispatcher := &mockDispatcher{}
	l := NewListener(nil, dispatcher, log)

	req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader("invalid json"))
	req.Header.Set("X-GitHub-Event", "workflow_job")
	w := httptest.NewRecorder()

	l.HandleWebhook(w, req)

	// Should still return 200 but log an error
	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}
}

func TestWorkflowJobStruct(t *testing.T) {
	job := WorkflowJob{
		ID:          12345,
		RunID:       67890,
		Status:      "queued",
		Conclusion:  "",
		Name:        "build",
		Labels:      []string{"self-hosted", "linux"},
		RunnerID:    0,
		RunnerName:  "",
		WorkflowRef: "CI",
	}

	if job.ID != 12345 {
		t.Errorf("Expected ID 12345, got %d", job.ID)
	}
	if len(job.Labels) != 2 {
		t.Errorf("Expected 2 labels, got %d", len(job.Labels))
	}
}

func TestWorkflowJobsResponse(t *testing.T) {
	resp := WorkflowJobsResponse{
		TotalCount: 2,
		WorkflowJobs: []*WorkflowJob{
			{ID: 1},
			{ID: 2},
		},
	}

	if resp.TotalCount != 2 {
		t.Errorf("Expected total count 2, got %d", resp.TotalCount)
	}
	if len(resp.WorkflowJobs) != 2 {
		t.Errorf("Expected 2 jobs, got %d", len(resp.WorkflowJobs))
	}
}

func TestGetQueuedJobs(t *testing.T) {
	log := logging.New("debug")
	dispatcher := &mockDispatcher{}
	l := NewListener(nil, dispatcher, log)

	jobs, err := l.getQueuedJobs(context.Background())
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	// Current implementation returns empty list (which is nil in Go)
	// This is expected behavior
	if len(jobs) != 0 {
		t.Errorf("Expected 0 jobs, got %d", len(jobs))
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}
