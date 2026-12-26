package github

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
)

// versionClient returns a client whose requests for the dates of a version get
// answers in turn, the last one again and again. It must be called in a synctest
// bubble, and sets the time there to noon on 2026-12-25.
func versionClient(t *testing.T, cfg config.GitHubConfig, answers ...answer) (c *Client, paths *[]string, logs *syncBuffer) {
	t.Helper()
	time.Sleep(time.Until(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)))

	paths, logs = &[]string{}, &syncBuffer{}
	var mu sync.Mutex
	rest := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		got := answer{status: http.StatusCreated, body: `{"token":"t","expires_at":"2100-01-01T00:00:00Z"}`}
		if !strings.HasSuffix(r.URL.Path, "/access_tokens") {
			mu.Lock()
			got = answers[min(len(*paths), len(answers)-1)]
			*paths = append(*paths, r.Method+" "+r.URL.Path)
			mu.Unlock()
		}
		header := http.Header{}
		for name, value := range got.header {
			header.Set(name, value)
		}
		return &http.Response{StatusCode: got.status, Body: io.NopCloser(strings.NewReader(got.body)), Header: header, Request: r}, nil
	})
	cfg.AppID, cfg.InstallationID, cfg.PrivateKey = 1, 2, testPrivateKey(t)
	c, err := newClient(cfg, &http.Client{Transport: rest, Timeout: restTimeout}, &http.Client{}, metrics.New(), logging.NewWithOutput("info", logs))
	if err != nil {
		t.Fatal(err)
	}
	return c, paths, logs
}

var testOrg = config.GitHubConfig{Scope: config.ScopeConfig{Type: "organization", Name: "o"}}

// watch checks a version for some time, and then expects the check to end.
func watch(t *testing.T, c *Client, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.WatchRunnerVersion(ctx, "2.339.1")
	}()
	time.Sleep(d)
	cancel()
	synctest.Wait()
	select {
	case <-done:
	default:
		t.Error("Expected the check to end with its context")
	}
}

func dates(registration, runtime string) answer {
	return answer{status: http.StatusOK, body: fmt.Sprintf(
		`{"runner_version":"2.339.1","registration_deprecates_at":%s,"runtime_deprecates_at":%s}`, registration, runtime)}
}

func TestWatchRunnerVersion_Dates(t *testing.T) {
	const (
		warning = `"level":"warn","message":"GitHub stops accepting Actions runner 2.339.1 on %s. Update arvm, or global.runner_version if you set it"`
		past    = `"level":"error","message":"GitHub no longer accepts Actions runner 2.339.1 since %s. Update arvm, or global.runner_version if you set it"`
		failed  = `"level":"warn"`
	)
	for _, tt := range []struct {
		name string
		got  answer
		want []string // Part of each line of the log
	}{
		{"no dates", dates(`null`, `null`), nil},
		{"missing dates", answer{status: 200, body: `{}`}, nil},
		{"more than two weeks", dates(`"2027-01-09T00:00:00Z"`, `null`), nil},
		{"two weeks", dates(`"2027-01-08T00:00:00Z"`, `null`), []string{fmt.Sprintf(warning, "2027-01-08")}},
		{"only runtime", dates(`null`, `"2026-12-30T00:00:00Z"`), []string{fmt.Sprintf(warning, "2026-12-30")}},
		{"runtime is earlier", dates(`"2027-01-05T00:00:00Z"`, `"2026-12-30T00:00:00Z"`), []string{fmt.Sprintf(warning, "2026-12-30")}},
		{"past", dates(`"2026-12-24T00:00:00Z"`, `"2027-02-01T00:00:00Z"`), []string{fmt.Sprintf(past, "2026-12-24")}},
		{"another time zone", dates(`null`, `"2026-12-31T01:00:00+02:00"`), []string{fmt.Sprintf(warning, "2026-12-30")}},
		{"far away", dates(`"9999-12-31T23:59:59Z"`, `null`), nil},
		{"zero", dates(`"0001-01-01T00:00:00Z"`, `null`), nil},
		{"only runtime is zero", dates(`"2026-12-30T00:00:00Z"`, `"0001-01-01T00:00:00Z"`), []string{fmt.Sprintf(warning, "2026-12-30")}},
		{"one is not a date", dates(`"soon"`, `"2026-12-30T00:00:00Z"`), []string{"registration_deprecates_at is not a date", fmt.Sprintf(warning, "2026-12-30")}},
		{"empty", dates(`""`, `null`), []string{"registration_deprecates_at is not a date"}},
		{"a number", dates(`5`, `null`), []string{failed}},
		{"not JSON", answer{status: 200, body: `<html>`}, []string{failed}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, paths, logs := versionClient(t, testOrg, tt.got)
				watch(t, c, time.Hour)
				if len(*paths) != 1 {
					t.Errorf("Expected one request, got %v", *paths)
				}
				lines := slices.Collect(strings.Lines(logs.String()))
				if len(lines) != len(tt.want) {
					t.Fatalf("Expected %d lines, got %s", len(tt.want), logs)
				}
				for i, want := range tt.want {
					// The time is in between the level and the message
					level, message, _ := strings.Cut(want, `,"message"`)
					if !strings.Contains(lines[i], level) || !strings.Contains(lines[i], message) {
						t.Errorf("Expected %s, got %s", want, lines[i])
					}
				}
			})
		})
	}
}

func TestWatchRunnerVersion_Paths(t *testing.T) {
	for _, tt := range []struct {
		cfg  config.GitHubConfig
		want string
	}{
		{testOrg, "GET /orgs/o/actions/runners/deprecations/2.339.1"},
		{config.GitHubConfig{Scope: config.ScopeConfig{Type: "repository", Name: "o/r"}}, "GET /repos/o/r/actions/runners/deprecations/2.339.1"},
	} {
		synctest.Test(t, func(t *testing.T) {
			c, paths, _ := versionClient(t, tt.cfg, dates(`null`, `null`))
			watch(t, c, time.Hour)
			if !slices.Equal(*paths, []string{tt.want}) {
				t.Errorf("Expected %s, got %v", tt.want, *paths)
			}
		})
	}
}

func TestWatchRunnerVersion_NextDay(t *testing.T) {
	ends := dates(`null`, `"2026-12-30T00:00:00Z"`)
	limited := answer{status: 403, body: `{}`, header: map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "1798207200"}}
	for _, tt := range []struct {
		name     string
		answers  []answer
		requests int
		logs     int
	}{
		{"not found", []answer{{status: 404, body: `{}`}}, 1, 1},
		{"server error", []answer{{status: 500, body: `{}`}, dates(`null`, `null`)}, 2, 1},
		{"forbidden", []answer{{status: 403, body: `{}`}}, 2, 2},
		{"rate limit", []answer{limited, dates(`null`, `null`)}, 2, 1},
		{"a date", []answer{ends}, 2, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, paths, logs := versionClient(t, testOrg, tt.answers...)
				watch(t, c, 25*time.Hour)
				if len(*paths) != tt.requests {
					t.Errorf("Expected %d requests, got %v", tt.requests, *paths)
				}
				if got := strings.Count(logs.String(), "\n"); got != tt.logs {
					t.Errorf("Expected %d lines, got %s", tt.logs, logs)
				}
			})
		})
	}
}

// A 404 for the installation says nothing about the dates.
func TestRunnerVersionEnd_NoInstallation(t *testing.T) {
	c, err := newClient(config.GitHubConfig{AppID: 1, InstallationID: 2, PrivateKey: testPrivateKey(t), Scope: testOrg.Scope},
		&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody, Header: http.Header{}, Request: r}, nil
		})}, &http.Client{}, metrics.New(), logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.runnerVersionEnd(t.Context(), "2.339.1"); err == nil || errors.Is(err, errNoVersionDates) {
		t.Errorf("Expected another error, got %v", err)
	}
}

func TestWatchRunnerVersion_NotFound(t *testing.T) {
	for _, tt := range []struct{ api, level string }{
		{"", "warn"},
		{"https://api.github.com", "warn"},
		{"https://api.tenant.ghe.com", "warn"},
		{"https://github.example.com/api/v3", "info"},
		{"https://ghe.com.example.com", "info"},
	} {
		t.Run(tt.api, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := testOrg
				cfg.APIURL = tt.api
				c, paths, logs := versionClient(t, cfg, answer{status: 404, body: `{}`})
				watch(t, c, 49*time.Hour)
				if len(*paths) != 1 {
					t.Errorf("Expected one request, got %v", *paths)
				}
				if got := logs.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, `"level":"`+tt.level+`"`) ||
					!strings.Contains(got, "how long it accepts Actions runner 2.339.1") {
					t.Errorf("Expected one line with the level %s, got %s", tt.level, got)
				}
				if got := strings.Contains(logs.String(), "may lack a permission"); got != (tt.level == "warn") {
					t.Errorf("Unexpected advice: %s", logs)
				}
			})
		})
	}
}

func TestWatchRunnerVersion_LongMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _, logs := versionClient(t, testOrg, answer{status: 500, body: `{"message":"` + strings.Repeat("ä", 100_000) + `"}`})
		watch(t, c, time.Hour)
		if got := logs.String(); len(got) > 1000 || !strings.Contains(got, "ä...") || strings.Contains(got, "�") {
			t.Errorf("Expected a short line, got %d bytes: %.1000s", len(got), got)
		}
	})
}
