// Package metrics records what arvm does, for Prometheus.
package metrics

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Label values must come from a small, fixed set, since each one creates new
// series. Never use IDs, URLs or anything else that a job or request controls.
const (
	resultSuccess  = "success"
	resultError    = "error"
	resultCanceled = "canceled"
	other          = "other"
)

// jobResults are the job results that GitHub is known to report.
var jobResults = []string{"succeeded", "failed", "canceled", "skipped", "abandoned"}

// httpMethods are the methods that get their own label value.
var httpMethods = []string{
	http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
	http.MethodPatch, http.MethodDelete, http.MethodOptions,
}

// Metrics holds the metrics of one server. Each has its own registry, so that
// several servers can run in one process.
type Metrics struct {
	registry *prometheus.Registry

	jobs                 *prometheus.CounterVec
	jobWait              *prometheus.HistogramVec
	jobDuration          *prometheus.HistogramVec
	provisioningDuration *prometheus.HistogramVec
	provisioningFailures *prometheus.CounterVec
	baseBuilds           *prometheus.CounterVec
	apiRequests          *prometheus.CounterVec
	apiRequestDuration   *prometheus.HistogramVec
	githubRequests       *prometheus.CounterVec
	giteaRequests        *prometheus.CounterVec
	rateLimit            *prometheus.GaugeVec
	rateLimitRemaining   *prometheus.GaugeVec
	backendOperations    *prometheus.CounterVec
}

// New creates metrics that include those of the Go runtime and the process.
func New() *Metrics {
	registry := prometheus.NewRegistry()
	registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	factory := promauto.With(registry)
	return &Metrics{
		registry: registry,
		jobs: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "arvm_jobs_completed_total",
			Help: "Jobs that completed, by their result.",
		}, []string{"pool", "result"}),
		jobWait: factory.NewHistogramVec(prometheus.HistogramOpts{
			Name: "arvm_job_wait_seconds",
			Help: "Time from when GitHub queued a job until a runner got it.",
			// GitHub ends jobs that wait for more than a day
			Buckets: []float64{5, 10, 15, 20, 30, 45, 60, 90, 120, 300, 600, 1800, 3600, 21600, 86400},
		}, []string{"pool"}),
		jobDuration: factory.NewHistogramVec(prometheus.HistogramOpts{
			Name: "arvm_job_duration_seconds",
			Help: "Time from when a runner got a job until the job completed.",
			// 10 seconds to 5 days, the longest that GitHub lets a job run
			Buckets: []float64{10, 30, 60, 120, 300, 600, 1200, 1800, 3600, 7200, 21600, 43200, 86400, 172800, 432000},
		}, []string{"pool"}),
		provisioningDuration: factory.NewHistogramVec(prometheus.HistogramOpts{
			Name: "arvm_runner_provisioning_duration_seconds",
			Help: "Time to create an instance and start a runner in it, when that succeeded.",
			// Includes waiting for a base, which may take 30 minutes to build
			Buckets: []float64{5, 10, 20, 30, 45, 60, 90, 120, 180, 300, 600, 1200, 1800, 2400},
		}, []string{"pool", "backend"}),
		provisioningFailures: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "arvm_runner_provisioning_failures_total",
			Help: "Runners that could not be provisioned.",
		}, []string{"pool", "backend"}),
		baseBuilds: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "arvm_base_builds_total",
			Help: "Builds of bases that runners are cloned from.",
		}, []string{"backend", "result"}),
		apiRequests: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "arvm_api_requests_total",
			Help: "Requests to the HTTP API that ended.",
		}, []string{"method", "path", "code"}),
		apiRequestDuration: factory.NewHistogramVec(prometheus.HistogramOpts{
			Name: "arvm_api_request_duration_seconds",
			Help: "Time to answer requests to the HTTP API, except those that follow logs.",
			// Deleting an instance can take longer than the default buckets
			Buckets: append(slices.Clone(prometheus.DefBuckets), 30),
		}, []string{"method", "path"}),
		githubRequests: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "arvm_github_requests_total",
			Help: "HTTP requests sent to GitHub, including retries.",
		}, []string{"endpoint", "method", "code"}),
		giteaRequests: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "arvm_gitea_requests_total",
			Help: "HTTP requests sent to Gitea.",
		}, []string{"endpoint", "method", "code"}),
		rateLimit: factory.NewGaugeVec(prometheus.GaugeOpts{
			Name: "arvm_github_rate_limit",
			Help: "Requests that GitHub allows per hour.",
		}, []string{"scope", "resource"}),
		rateLimitRemaining: factory.NewGaugeVec(prometheus.GaugeOpts{
			Name: "arvm_github_rate_limit_remaining",
			Help: "Requests that are left until GitHub's limit is reset.",
		}, []string{"scope", "resource"}),
		backendOperations: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "arvm_backend_operations_total",
			Help: "Operations on backends.",
		}, []string{"backend", "operation", "result"}),
	}
}

// Registry returns the registry of the metrics, to which others can be added.
func (m *Metrics) Registry() *prometheus.Registry {
	return m.registry
}

// Handler serves the metrics. If any cannot be collected, it responds with an
// error instead of leaving them out, so that the scrape counts as failed.
func (m *Metrics) Handler(errorLog promhttp.Logger) http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{
		ErrorLog:      errorLog,
		ErrorHandling: promhttp.HTTPErrorOnError,
	})
}

// AddPool makes the counters of a pool start at 0. Prometheus cannot see the
// first increase of a counter that did not exist before.
func (m *Metrics) AddPool(pool, backend string) {
	for _, result := range []string{"succeeded", "failed", "canceled"} {
		m.jobs.WithLabelValues(pool, result)
	}
	m.provisioningFailures.WithLabelValues(pool, backend)
}

// AddGitHubPool makes the histogram of the waiting times of a pool start at 0. Other
// providers do not say how long a job waited.
func (m *Metrics) AddGitHubPool(pool string) {
	m.jobWait.WithLabelValues(pool)
}

// AddCloning makes the counter of base builds of a backend start at 0.
func (m *Metrics) AddCloning(backend string) {
	for _, result := range []string{resultSuccess, resultError, resultCanceled} {
		m.baseBuilds.WithLabelValues(backend, result)
	}
}

// JobCompleted records a completed job.
func (m *Metrics) JobCompleted(pool, result string) {
	result = strings.ToLower(result)
	if !slices.Contains(jobResults, result) {
		result = other
	}
	m.jobs.WithLabelValues(pool, result).Inc()
}

// JobWaited records how long a job waited for its runner.
func (m *Metrics) JobWaited(pool string, d time.Duration) {
	m.jobWait.WithLabelValues(pool).Observe(max(0, d.Seconds()))
}

// JobDuration records how long a job ran.
func (m *Metrics) JobDuration(pool string, d time.Duration) {
	m.jobDuration.WithLabelValues(pool).Observe(max(0, d.Seconds()))
}

// RunnerProvisioned records how long it took to provision a runner.
func (m *Metrics) RunnerProvisioned(pool, backend string, d time.Duration) {
	m.provisioningDuration.WithLabelValues(pool, backend).Observe(d.Seconds())
}

// ProvisioningFailed records a runner that could not be provisioned.
func (m *Metrics) ProvisioningFailed(pool, backend string) {
	m.provisioningFailures.WithLabelValues(pool, backend).Inc()
}

// BaseBuilt records a build of a base.
func (m *Metrics) BaseBuilt(backend string, err error) {
	m.baseBuilds.WithLabelValues(backend, resultOf(err)).Inc()
}

// APIRequest records a request to the HTTP API. path is the template of its
// route, not the path of the request.
func (m *Metrics) APIRequest(method, path string, code int) {
	m.apiRequests.WithLabelValues(knownMethod(method), path, strconv.Itoa(code)).Inc()
}

// APIRequestDuration records how long a request to the HTTP API took.
func (m *Metrics) APIRequestDuration(method, path string, d time.Duration) {
	m.apiRequestDuration.WithLabelValues(knownMethod(method), path).Observe(d.Seconds())
}

// GitHubRequest records a request to GitHub. endpoint is a fixed name, not the
// path of the request. code is ignored if there is an error.
func (m *Metrics) GitHubRequest(endpoint, method string, code int, err error) {
	countRequest(m.githubRequests, endpoint, method, code, err)
}

// RateLimit sets how many requests GitHub allows, and how many are left. scope is a name
// from the configuration, and resource is a fixed name.
func (m *Metrics) RateLimit(scope, resource string, limit, remaining int) {
	m.rateLimit.WithLabelValues(scope, resource).Set(float64(limit))
	m.rateLimitRemaining.WithLabelValues(scope, resource).Set(float64(remaining))
}

// RemoveRateLimit removes a limit that is not known any more.
func (m *Metrics) RemoveRateLimit(scope, resource string) {
	m.rateLimit.DeleteLabelValues(scope, resource)
	m.rateLimitRemaining.DeleteLabelValues(scope, resource)
}

// GiteaRequest is like GitHubRequest, but for a request to Gitea.
func (m *Metrics) GiteaRequest(endpoint, method string, code int, err error) {
	countRequest(m.giteaRequests, endpoint, method, code, err)
}

func countRequest(requests *prometheus.CounterVec, endpoint, method string, code int, err error) {
	result := strconv.Itoa(code)
	if err != nil {
		result = resultOf(err)
	}
	requests.WithLabelValues(endpoint, knownMethod(method), result).Inc()
}

// BackendOperation records an operation on a backend.
func (m *Metrics) BackendOperation(backend, operation string, err error) {
	m.backendOperations.WithLabelValues(backend, operation, resultOf(err)).Inc()
}

// resultOf tells cancellation apart, since it happens when a client stops
// following logs or arvm stops, and is not a failure.
func resultOf(err error) string {
	switch {
	case err == nil:
		return resultSuccess
	case errors.Is(err, context.Canceled):
		return resultCanceled
	}
	return resultError
}

func knownMethod(method string) string {
	if slices.Contains(httpMethods, method) {
		return method
	}
	return other
}
