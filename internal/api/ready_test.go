package api

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/metrics/metricstest"
)

func TestReady(t *testing.T) {
	now := time.Unix(1000, 0)
	for _, tt := range []struct {
		name  string
		last  time.Time
		pools bool // Whether there are GitHub pools
		ready bool
		want  metricstest.Series
	}{
		{"170 seconds ago", now.Add(-170 * time.Second), true, true, metricstest.Series{"arvm_github_last_response_timestamp_seconds": 830}},
		{"3 minutes ago", now.Add(-3 * time.Minute), true, true, metricstest.Series{"arvm_github_last_response_timestamp_seconds": 820}},
		{"190 seconds ago", now.Add(-190 * time.Second), true, false, metricstest.Series{"arvm_github_last_response_timestamp_seconds": 810}},
		{"before the first answer", time.Time{}, true, false, metricstest.Series{"arvm_github_last_response_timestamp_seconds": 0}},
		{"no GitHub pools", time.Time{}, false, true, metricstest.Series{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := setupDashboard(t, "none")
			srv.now = func() time.Time { return now }
			srv.WatchGitHub(func() (time.Time, bool) { return tt.last, tt.pools })
			scrape(t, srv, "").Check(t, "arvm_github_last_response", tt.want)

			code, body, badge, class := http.StatusOK, `{"status":"ready"}`, "ok", "tint-ok"
			if !tt.ready {
				code, body, badge, class = http.StatusServiceUnavailable, `{"status":"not ready"}`, "no connection to GitHub", "tint-danger"
			}
			checkBody(t, visit(srv, http.MethodGet, "/", "", ""), class+`" data-testid="health">`+badge+"<")

			// Neither endpoint needs a token or an allowed host, or says more
			srv.cfg.Auth.Mode = "required"
			for _, path := range []string{"/ready", "/api/v1/ready"} {
				w := request(srv, http.MethodGet, path, withHost("runner-host"))
				checkStatus(t, w, code, "")
				if got := strings.TrimSpace(w.Body.String()); got != body {
					t.Errorf("Expected %s, got %s", body, got)
				}
			}
			checkStatus(t, request(srv, http.MethodGet, "/health"), http.StatusOK, "")
		})
	}
}

// Each provider with pools must answer. Gitea is only asked after each interval.
func TestReady_Gitea(t *testing.T) {
	now := time.Unix(10000, 0)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	for _, tt := range []struct {
		name     string
		gitHub   time.Time
		pools    bool // Whether there are GitHub pools
		gitea    time.Time
		interval time.Duration
		badge    string
	}{
		{"both answer", ago(time.Minute), true, ago(10 * time.Second), 10 * time.Second, "ok"},
		{"only Gitea answers", ago(time.Hour), true, ago(10 * time.Second), 10 * time.Second, "no connection to GitHub"},
		{"only GitHub answers", ago(time.Minute), true, ago(time.Hour), 10 * time.Second, "no connection to Gitea"},
		{"none answers", time.Time{}, true, time.Time{}, 10 * time.Second, "no connection to GitHub and Gitea"},
		{"no GitHub pools", time.Time{}, false, ago(10 * time.Second), 10 * time.Second, "ok"},
		{"no GitHub pools and no answer yet", time.Time{}, false, time.Time{}, 10 * time.Second, "no connection to Gitea"},
		{"at the limit", time.Time{}, false, ago(3*time.Minute + 10*time.Second), 10 * time.Second, "ok"},
		{"after the limit", time.Time{}, false, ago(3*time.Minute + 11*time.Second), 10 * time.Second, "no connection to Gitea"},
		{"long interval", time.Time{}, false, ago(time.Hour), time.Hour, "ok"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := setupDashboard(t, "none")
			srv.now = func() time.Time { return now }
			srv.WatchGitHub(func() (time.Time, bool) { return tt.gitHub, tt.pools })
			srv.WatchGitea(func() time.Time { return tt.gitea }, tt.interval)

			code, class := http.StatusOK, "tint-ok"
			if tt.badge != "ok" {
				code, class = http.StatusServiceUnavailable, "tint-danger"
			}
			checkBody(t, visit(srv, http.MethodGet, "/", "", ""), class+`" data-testid="health">`+tt.badge+"<")
			checkStatus(t, request(srv, http.MethodGet, "/ready"), code, "")
		})
	}
}
