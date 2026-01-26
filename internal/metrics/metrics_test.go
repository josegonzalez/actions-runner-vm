package metrics

import (
	"os"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

func TestRecordRunnerState(t *testing.T) {
	// Just ensure no panic
	RecordRunnerState("test-pool", "idle", 5)
	RecordRunnerState("test-pool", "busy", 3)
}

func TestRecordJobCompleted(t *testing.T) {
	RecordJobCompleted("test-pool", "completed", 120.5)
	RecordJobCompleted("test-pool", "failed", 30.0)
}

func TestRecordRunnerProvisioned(t *testing.T) {
	RecordRunnerProvisioned("test-pool", "orbstack", 45.0)
	RecordRunnerProvisioned("test-pool", "incus-vm", 60.0)
}

func TestRecordAPIRequest(t *testing.T) {
	RecordAPIRequest("GET", "/api/v1/runners", "200", 0.05)
	RecordAPIRequest("POST", "/api/v1/pools/test/enable", "204", 0.01)
}

func TestRecordGitHubAPIRequest(t *testing.T) {
	RecordGitHubAPIRequest("list_runners", "success")
	RecordGitHubAPIRequest("create_runner", "error")
}

func TestRecordBackendOperation(t *testing.T) {
	RecordBackendOperation("orbstack", "create", "success")
	RecordBackendOperation("incus-vm", "delete", "error")
}

func TestUpdateQueueMetrics(t *testing.T) {
	UpdateQueueMetrics(10, 5)
	UpdateQueueMetrics(0, 0)
}

func TestMetricsRegistration(t *testing.T) {
	// Verify metrics are registered with prometheus
	tests := []struct {
		name   string
		metric prometheus.Collector
	}{
		{"RunnersTotal", RunnersTotal},
		{"JobsTotal", JobsTotal},
		{"JobDuration", JobDuration},
		{"RunnerProvisioningDuration", RunnerProvisioningDuration},
		{"APIRequestsTotal", APIRequestsTotal},
		{"APIRequestDuration", APIRequestDuration},
		{"GitHubAPIRequestsTotal", GitHubAPIRequestsTotal},
		{"BackendOperationsTotal", BackendOperationsTotal},
		{"QueueSize", QueueSize},
		{"ActiveJobs", ActiveJobs},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.metric == nil {
				t.Errorf("%s is nil", tt.name)
			}
		})
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}
