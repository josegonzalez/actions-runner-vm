// Package metrics provides Prometheus metrics.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// RunnersTotal is the total number of runners.
	RunnersTotal = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "arvm_runners_total",
			Help: "Total number of runners",
		},
		[]string{"pool", "state"},
	)

	// JobsTotal is the total number of jobs processed.
	JobsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "arvm_jobs_total",
			Help: "Total number of jobs processed",
		},
		[]string{"pool", "status"},
	)

	// JobDuration is the duration of jobs.
	JobDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "arvm_job_duration_seconds",
			Help:    "Duration of jobs in seconds",
			Buckets: prometheus.ExponentialBuckets(1, 2, 15), // 1s to ~9h
		},
		[]string{"pool"},
	)

	// RunnerProvisioningDuration is the time to provision a runner.
	RunnerProvisioningDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "arvm_runner_provisioning_duration_seconds",
			Help:    "Time to provision a runner in seconds",
			Buckets: prometheus.ExponentialBuckets(1, 2, 10), // 1s to ~17m
		},
		[]string{"pool", "backend"},
	)

	// APIRequestsTotal is the total number of API requests.
	APIRequestsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "arvm_api_requests_total",
			Help: "Total number of API requests",
		},
		[]string{"method", "path", "status"},
	)

	// APIRequestDuration is the duration of API requests.
	APIRequestDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "arvm_api_request_duration_seconds",
			Help:    "Duration of API requests in seconds",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"method", "path"},
	)

	// GitHubAPIRequestsTotal is the total number of GitHub API requests.
	GitHubAPIRequestsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "arvm_github_api_requests_total",
			Help: "Total number of GitHub API requests",
		},
		[]string{"endpoint", "status"},
	)

	// BackendOperationsTotal is the total number of backend operations.
	BackendOperationsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "arvm_backend_operations_total",
			Help: "Total number of backend operations",
		},
		[]string{"backend", "operation", "status"},
	)

	// QueueSize is the current size of the job queue.
	QueueSize = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "arvm_queue_size",
			Help: "Current size of the job queue",
		},
	)

	// ActiveJobs is the number of currently active jobs.
	ActiveJobs = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "arvm_active_jobs",
			Help: "Number of currently active jobs",
		},
	)
)

// RecordRunnerState updates the runner state metric.
func RecordRunnerState(pool, state string, count float64) {
	RunnersTotal.WithLabelValues(pool, state).Set(count)
}

// RecordJobCompleted records a completed job.
func RecordJobCompleted(pool, status string, duration float64) {
	JobsTotal.WithLabelValues(pool, status).Inc()
	JobDuration.WithLabelValues(pool).Observe(duration)
}

// RecordRunnerProvisioned records runner provisioning time.
func RecordRunnerProvisioned(pool, backend string, duration float64) {
	RunnerProvisioningDuration.WithLabelValues(pool, backend).Observe(duration)
}

// RecordAPIRequest records an API request.
func RecordAPIRequest(method, path, status string, duration float64) {
	APIRequestsTotal.WithLabelValues(method, path, status).Inc()
	APIRequestDuration.WithLabelValues(method, path).Observe(duration)
}

// RecordGitHubAPIRequest records a GitHub API request.
func RecordGitHubAPIRequest(endpoint, status string) {
	GitHubAPIRequestsTotal.WithLabelValues(endpoint, status).Inc()
}

// RecordBackendOperation records a backend operation.
func RecordBackendOperation(backend, operation, status string) {
	BackendOperationsTotal.WithLabelValues(backend, operation, status).Inc()
}

// UpdateQueueMetrics updates queue-related metrics.
func UpdateQueueMetrics(queueSize, activeJobs int) {
	QueueSize.Set(float64(queueSize))
	ActiveJobs.Set(float64(activeJobs))
}
