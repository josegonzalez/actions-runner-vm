package gitea

import (
	"context"
	"net/http"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics/metricstest"
)

func TestEndpointName(t *testing.T) {
	for _, tt := range []struct{ url, want string }{
		{"https://gitea/api/v1/admin/actions/jobs?status=queued", "jobs"},
		{"https://gitea/sub/path/api/v1/orgs/o/actions/jobs", "jobs"},
		{"https://gitea/api/v1/repos/o/r/actions/jobs/5", "jobs"},
		{"https://gitea/api/v1/orgs/o/actions/runners?limit=1", "runners"},
		{"https://gitea/api/v1/repos/actions/jobs/actions/runners/5", "runners"},
		{"https://gitea/api/v1/repos/actions/runners/actions/jobs/5", "jobs"},
		{"https://gitea/api/v1/orgs/o/actions/runners/registration-token", "registration_token"},
		{"https://gitea/api/actions/runner.v1.RunnerService/Register", "register"},
		{"https://gitea/api/v1/repos/o/r/actions/runners/name", "other"},
		{"https://gitea/user/login", "other"},
	} {
		r, err := http.NewRequest(http.MethodGet, tt.url, nil)
		if err != nil {
			t.Fatal(err)
		}

		if got := endpointName(r); got != tt.want {
			t.Errorf("%s: expected %s, got %s", tt.url, tt.want, got)
		}
	}
}

// The labels must not have names or IDs, since each value is a series of its own.
func TestClientCountsRequests(t *testing.T) {
	server := newFakeGitea(t, map[string]http.HandlerFunc{
		"GET /api/v1/orgs/org1/actions/jobs":                        respond(http.StatusOK, `{"total_count":0,"jobs":[]}`),
		"GET /api/v1/repos/org1/a/actions/jobs/1":                   respond(http.StatusOK, `{"id":1,"status":"completed"}`),
		"GET /api/v1/repos/org1/b/actions/jobs/2":                   respond(http.StatusOK, `{"id":2,"status":"completed"}`),
		"GET /api/v1/orgs/org1/actions/runners/3":                   respond(http.StatusOK, `{"id":3}`),
		"GET /api/v1/orgs/org1/actions/runners/4":                   respond(http.StatusOK, `{"id":4}`),
		"DELETE /api/v1/orgs/org1/actions/runners/3":                respond(http.StatusNoContent, ""),
		"DELETE /api/v1/orgs/org1/actions/runners/4":                respond(http.StatusNoContent, ""),
		"POST /api/v1/orgs/org1/actions/runners/registration-token": respond(http.StatusInternalServerError, ""),
	})
	m := metrics.New()
	c, err := NewClient(testConfig(server.URL), m)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := c.ListJobs(ctx, JobQueued); err != nil {
		t.Error(err)
	}
	for i, repository := range []string{"org1/a", "org1/b"} {
		_, _ = c.GetJob(ctx, repository, int64(i+1))
		if _, err := c.GetRunner(ctx, int64(i+3)); err != nil {
			t.Error(err)
		}
		if err := c.DeleteRunner(ctx, int64(i+3)); err != nil {
			t.Error(err)
		}
	}
	if _, err := c.Register(ctx, "r1", []string{"linux"}); err == nil {
		t.Error("Expected an error without a registration token")
	}
	server.Close()
	if _, err := c.GetRunner(ctx, 3); err == nil {
		t.Error("Expected an error without a server")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c.GetRunner(canceled, 3); err == nil {
		t.Error("Expected an error")
	}
	metricstest.Gather(t, m).Check(t, "arvm_", metricstest.Series{
		`arvm_gitea_requests_total{code="200",endpoint="jobs",method="GET"}`:                1 + 2,
		`arvm_gitea_requests_total{code="200",endpoint="runners",method="GET"}`:             2,
		`arvm_gitea_requests_total{code="204",endpoint="runners",method="DELETE"}`:          2,
		`arvm_gitea_requests_total{code="500",endpoint="registration_token",method="POST"}`: 1,
		`arvm_gitea_requests_total{code="canceled",endpoint="runners",method="GET"}`:        1,
		`arvm_gitea_requests_total{code="error",endpoint="runners",method="GET"}`:           1,
	})
}
