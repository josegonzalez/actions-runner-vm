package types

import (
	"testing"
)

func TestJob(t *testing.T) {
	job := Job{
		ID:           1,
		GitHubJobID:  12345,
		GitHubRunID:  67890,
		Labels:       []string{"self-hosted", "linux", "x64"},
		Repository:   "owner/repo",
		WorkflowName: "CI",
		JobName:      "build",
		JITConfig:    "encoded-config",
	}

	if job.ID != 1 {
		t.Errorf("Expected ID=1, got %d", job.ID)
	}
	if job.GitHubJobID != 12345 {
		t.Errorf("Expected GitHubJobID=12345, got %d", job.GitHubJobID)
	}
	if job.GitHubRunID != 67890 {
		t.Errorf("Expected GitHubRunID=67890, got %d", job.GitHubRunID)
	}
	if len(job.Labels) != 3 {
		t.Errorf("Expected 3 labels, got %d", len(job.Labels))
	}
	if job.Repository != "owner/repo" {
		t.Errorf("Expected Repository=owner/repo, got %s", job.Repository)
	}
	if job.WorkflowName != "CI" {
		t.Errorf("Expected WorkflowName=CI, got %s", job.WorkflowName)
	}
	if job.JobName != "build" {
		t.Errorf("Expected JobName=build, got %s", job.JobName)
	}
	if job.JITConfig != "encoded-config" {
		t.Errorf("Expected JITConfig=encoded-config, got %s", job.JITConfig)
	}
}

func TestJobLabels(t *testing.T) {
	job := Job{
		Labels: []string{"self-hosted", "linux"},
	}

	// Check label presence
	hasLinux := false
	for _, l := range job.Labels {
		if l == "linux" {
			hasLinux = true
		}
	}
	if !hasLinux {
		t.Error("Expected job to have linux label")
	}
}
