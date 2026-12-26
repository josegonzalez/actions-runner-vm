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

// The footer is on every page, so it must not tell more than /ready to those who may not
// read.
func TestReady_FooterWithoutPermission(t *testing.T) {
	down := func() (time.Time, bool) { return time.Time{}, true }
	for name, tt := range map[string]struct {
		mode, path, host string
		scopes           []string // Of the session, if it has any
		gitea            bool
		want             string
	}{
		"sign-in page":                         {"required", "/signin", "localhost", nil, true, "not ready"},
		"sign-in page without Gitea":           {"required", "/signin", "localhost", nil, false, "not ready"},
		"signed in":                            {"required", "/", "localhost", []string{"read"}, true, "no connection to GitHub and Gitea"},
		"signed in without Gitea":              {"required", "/", "localhost", []string{"read"}, false, "no connection to GitHub"},
		"no authentication is needed":          {"none", "/", "localhost", nil, true, "no connection to GitHub and Gitea"},
		"no token is needed":                   {"optional", "/", "localhost", nil, true, "no connection to GitHub and Gitea"},
		"sign-in page without need":            {"none", "/signin", "localhost", nil, true, "no connection to GitHub and Gitea"},
		"refused name, none":                   {"none", "/", "runner-host", nil, true, "not ready"},
		"refused name, optional":               {"optional", "/", "runner-host", nil, true, "not ready"},
		"refused name, none, sign-in page":     {"none", "/signin", "runner-host", nil, true, "not ready"},
		"refused name, optional, sign-in page": {"optional", "/signin", "runner-host", nil, true, "not ready"},
		"signed in at another name":            {"optional", "/", "runner-host", []string{"read"}, true, "no connection to GitHub and Gitea"},
	} {
		t.Run(name, func(t *testing.T) {
			srv, s := setupDashboard(t, tt.mode)
			srv.WatchGitHub(down)
			if tt.gitea {
				srv.WatchGitea(func() time.Time { return time.Time{} }, time.Second)
			}
			secret := ""
			if tt.scopes != nil {
				_, token, err := s.CreateToken("t", tt.scopes, 0)
				if err != nil {
					t.Fatal(err)
				}
				secret = token
			}
			status := http.StatusOK
			if tt.host != "localhost" && tt.path == "/" && secret == "" {
				status = http.StatusForbidden
			}
			w := visit(srv, http.MethodGet, tt.path, secret, "", func(r *http.Request) { r.Host = tt.host })
			checkStatus(t, w, status, "")
			checkBody(t, w, `tint-danger" data-testid="health">`+tt.want+"<")
			if tt.want == "not ready" && strings.Contains(w.Body.String(), "no connection") {
				t.Error("Expected no names of providers")
			}
		})
	}
}
