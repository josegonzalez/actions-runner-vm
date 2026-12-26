package metrics_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics/metricstest"
	"github.com/prometheus/client_golang/prometheus/testutil/promlint"
)

// recordAll records each metric at least once.
func recordAll(m *metrics.Metrics) {
	m.JobCompleted("p", "succeeded")
	m.JobWaited("p", -time.Second)
	m.JobDuration("p", time.Minute)
	m.RunnerProvisioned("p", "b", time.Minute)
	m.ProvisioningFailed("p", "b")
	m.BaseBuilt("b", nil)
	m.APIRequest(http.MethodGet, "/health", http.StatusOK)
	m.APIRequestDuration(http.MethodGet, "/health", time.Second)
	m.GitHubRequest("messages", http.MethodGet, http.StatusOK, nil)
	m.RateLimit("o", "core", 5000, 4990)
	m.GiteaRequest("jobs", http.MethodGet, http.StatusOK, nil)
	m.BackendOperation("b", "create", nil)
}

func TestHandler(t *testing.T) {
	m := metrics.New()
	recordAll(m)

	w := httptest.NewRecorder()
	m.Handler(nil).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Errorf("Unexpected response: %d, %v", w.Code, w.Header())
	}

	metricstest.Parse(t, w.Body).Check(t, "arvm_", metricstest.Series{
		`arvm_jobs_completed_total{pool="p",result="succeeded"}`:                         1,
		`arvm_job_wait_seconds_count{pool="p"}`:                                          1,
		`arvm_job_wait_seconds_sum{pool="p"}`:                                            0,
		`arvm_job_duration_seconds_count{pool="p"}`:                                      1,
		`arvm_job_duration_seconds_sum{pool="p"}`:                                        60,
		`arvm_runner_provisioning_duration_seconds_count{backend="b",pool="p"}`:          1,
		`arvm_runner_provisioning_duration_seconds_sum{backend="b",pool="p"}`:            60,
		`arvm_runner_provisioning_failures_total{backend="b",pool="p"}`:                  1,
		`arvm_base_builds_total{backend="b",result="success"}`:                           1,
		`arvm_api_requests_total{code="200",method="GET",path="/health"}`:                1,
		`arvm_api_request_duration_seconds_count{method="GET",path="/health"}`:           1,
		`arvm_api_request_duration_seconds_sum{method="GET",path="/health"}`:             1,
		`arvm_github_requests_total{code="200",endpoint="messages",method="GET"}`:        1,
		`arvm_github_rate_limit{resource="core",scope="o"}`:                              5000,
		`arvm_github_rate_limit_remaining{resource="core",scope="o"}`:                    4990,
		`arvm_gitea_requests_total{code="200",endpoint="jobs",method="GET"}`:             1,
		`arvm_backend_operations_total{backend="b",operation="create",result="success"}`: 1,
	})
}

func TestRuntimeMetrics(t *testing.T) {
	if got := metricstest.Gather(t, metrics.New()); got["go_goroutines"] < 1 {
		t.Errorf("Expected metrics of the Go runtime, got %v", got)
	}
}

func TestConventions(t *testing.T) {
	m := metrics.New()
	recordAll(m)
	families, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	problems, err := promlint.NewWithMetricFamilies(families).Lint()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Errorf("%s: %s", p.Metric, p.Text)
	}
}

// Prometheus finds quantiles between the limits of the buckets.
func TestJobWaited_Buckets(t *testing.T) {
	for wait, limits := range map[time.Duration][2]string{
		42 * time.Second: {"30", "45"},
		5 * time.Hour:    {"3600", "21600"},
		23 * time.Hour:   {"21600", "86400"},
	} {
		m := metrics.New()
		m.JobWaited("p", wait)
		w := httptest.NewRecorder()
		m.Handler(nil).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		for i, limit := range limits {
			if want := fmt.Sprintf(`arvm_job_wait_seconds_bucket{pool="p",le="%s"} %d`, limit, i); !strings.Contains(w.Body.String(), want) {
				t.Errorf("%s: expected %s in:\n%s", wait, want, w.Body.String())
			}
		}
	}
}

func TestAddGitHubPool(t *testing.T) {
	m := metrics.New()
	m.AddGitHubPool("p")
	metricstest.Gather(t, m).Check(t, "arvm_", metricstest.Series{
		`arvm_job_wait_seconds_count{pool="p"}`: 0,
		`arvm_job_wait_seconds_sum{pool="p"}`:   0,
	})
}

func TestAddPool(t *testing.T) {
	m := metrics.New()
	m.AddPool("p", "b")
	metricstest.Gather(t, m).Check(t, "arvm_", metricstest.Series{
		`arvm_jobs_completed_total{pool="p",result="succeeded"}`:        0,
		`arvm_jobs_completed_total{pool="p",result="failed"}`:           0,
		`arvm_jobs_completed_total{pool="p",result="canceled"}`:         0,
		`arvm_runner_provisioning_failures_total{backend="b",pool="p"}`: 0,
	})
}

func TestBaseBuilds(t *testing.T) {
	m := metrics.New()
	m.AddCloning("b")
	want := metricstest.Series{
		`arvm_base_builds_total{backend="b",result="success"}`:  0,
		`arvm_base_builds_total{backend="b",result="error"}`:    0,
		`arvm_base_builds_total{backend="b",result="canceled"}`: 0,
	}
	metricstest.Gather(t, m).Check(t, "arvm_", want)

	m.BaseBuilt("b", context.DeadlineExceeded)
	m.BaseBuilt("b", context.Canceled)
	want[`arvm_base_builds_total{backend="b",result="error"}`] = 1
	want[`arvm_base_builds_total{backend="b",result="canceled"}`] = 1
	metricstest.Gather(t, m).Check(t, "arvm_", want)
}

func TestLabelsAreBounded(t *testing.T) {
	m := metrics.New()
	for i := range 100 {
		m.JobCompleted("p", fmt.Sprintf("result-%d", i))
		m.APIRequest(fmt.Sprintf("METHOD%d", i), "unmatched", http.StatusNotFound)
	}
	m.JobCompleted("p", "")
	m.JobCompleted("p", "Failed")

	got := metricstest.Gather(t, m)
	got.Check(t, "arvm_", metricstest.Series{
		`arvm_jobs_completed_total{pool="p",result="other"}`:                  101,
		`arvm_jobs_completed_total{pool="p",result="failed"}`:                 1,
		`arvm_api_requests_total{code="404",method="other",path="unmatched"}`: 100,
	})
}

func TestResults(t *testing.T) {
	m := metrics.New()
	m.BackendOperation("b", "exec", nil)
	m.BackendOperation("b", "exec", errors.New("no such instance"))
	m.BackendOperation("b", "exec", fmt.Errorf("exec failed: %w", context.Canceled))
	m.BackendOperation("b", "exec", context.DeadlineExceeded)
	m.GitHubRequest("runners", http.MethodDelete, http.StatusNotFound, nil)
	m.GitHubRequest("runners", http.MethodDelete, 0, errors.New("connection refused"))

	metricstest.Gather(t, m).Check(t, "arvm_", metricstest.Series{
		`arvm_backend_operations_total{backend="b",operation="exec",result="success"}`:  1,
		`arvm_backend_operations_total{backend="b",operation="exec",result="error"}`:    2,
		`arvm_backend_operations_total{backend="b",operation="exec",result="canceled"}`: 1,
		`arvm_github_requests_total{code="404",endpoint="runners",method="DELETE"}`:     1,
		`arvm_github_requests_total{code="error",endpoint="runners",method="DELETE"}`:   1,
	})
}

func TestJobDurationIsNotNegative(t *testing.T) {
	m := metrics.New()
	m.JobDuration("p", -time.Second)
	metricstest.Gather(t, m).Check(t, "arvm_", metricstest.Series{
		`arvm_job_duration_seconds_count{pool="p"}`: 1,
		`arvm_job_duration_seconds_sum{pool="p"}`:   0,
	})
}
