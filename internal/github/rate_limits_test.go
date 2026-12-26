package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics/metricstest"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// watchLimits reads the rate limits until the test ends.
func watchLimits(t *testing.T, c *Client) {
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.WatchRateLimits(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		time.Sleep(restTimeout) // The HTTP client keeps a timer after an error
	})
}

func limitsAnswer(resources string) answer {
	return answer{status: 200, body: `{"resources":{"search":{"limit":30,"remaining":18,"reset":1798207200}` + resources + `}}`}
}

const coreLimit = `,"core":{"limit":5000,"remaining":4990,"reset":1798207200}`

func TestWatchRateLimits(t *testing.T) {
	const limit, remaining = `arvm_github_rate_limit{resource="%s",scope="o"}`, `arvm_github_rate_limit_remaining{resource="%s",scope="o"}`
	core := metricstest.Series{fmt.Sprintf(limit, "core"): 5000, fmt.Sprintf(remaining, "core"): 4990}
	both := metricstest.Series{
		fmt.Sprintf(limit, "core"): 5000, fmt.Sprintf(remaining, "core"): 4990,
		fmt.Sprintf(limit, "actions_runner_registration"): 10000, fmt.Sprintf(remaining, "actions_runner_registration"): 9999,
	}
	all := limitsAnswer(coreLimit + `,"actions_runner_registration":{"limit":10000,"remaining":9999,"reset":1798207200}`)
	none := metricstest.Series{}
	failed, missing := answer{status: 500, body: `{}`}, answer{status: 404, body: `{}`}
	for _, tt := range []struct {
		name    string
		answers []answer             // One each minute
		want    []metricstest.Series // After each
		logs    []string             // The levels
	}{
		{"both", []answer{all, all}, []metricstest.Series{both, both}, nil},
		{"one is missing", []answer{all, limitsAnswer(coreLimit)}, []metricstest.Series{both, core}, nil},
		{"outage", []answer{all, failed, failed, all, failed}, []metricstest.Series{both, none, none, both, none}, []string{"warn", "warn"}},
		{"no limits", []answer{missing, missing}, []metricstest.Series{none, none}, []string{"info"}},
		{"no resources", []answer{{status: 200, body: `{}`}}, []metricstest.Series{none}, []string{"warn"}},
		{"not from GitHub", []answer{{status: 200, body: `<html>`}}, []metricstest.Series{none}, []string{"warn"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, paths, logs := versionClient(t, testOrg, tt.answers...)
				watchLimits(t, c)
				for _, want := range tt.want {
					time.Sleep(limitsInterval / 2)
					metricstest.Gather(t, c.metrics).Check(t, "arvm_github_rate", want)
					time.Sleep(limitsInterval / 2)
				}
				synctest.Wait()
				if want := slices.Repeat([]string{"GET /rate_limit"}, len(tt.want)+1); !slices.Equal(*paths, want) {
					t.Errorf("Expected one request a minute, got %v", *paths)
				}
				var levels []string
				for line := range strings.Lines(logs.String()) {
					_, level, _ := strings.Cut(line, `"level":"`)
					level, _, _ = strings.Cut(level, `"`)
					levels = append(levels, level)
				}
				// The last answer comes once more
				if fmt.Sprint(levels) != fmt.Sprint(tt.logs) {
					t.Errorf("Expected %v, got %s", tt.logs, logs)
				}
			})
		})
	}
}

func TestWatchRateLimits_IsCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _, _ := versionClient(t, testOrg, limitsAnswer(coreLimit))
		watchLimits(t, c)
		synctest.Wait()
		if got := metricstest.Gather(t, c.metrics)[`arvm_github_requests_total{code="200",endpoint="rate_limit",method="GET"}`]; got != 1 {
			t.Errorf("Expected one request, got %v", got)
		}
	})
}

// The client refuses requests by itself while none are left. That is like an answer of
// GitHub that refuses them, and ends with the limit.
func TestWatchRateLimits_NoneLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		empty := limitsAnswer(fmt.Sprintf(`,"core":{"limit":5000,"remaining":0,"reset":%d}`, time.Date(2026, 12, 25, 12, 30, 0, 0, time.UTC).Unix()))
		online := answer{status: 200, body: `{"id":42,"name":"r1","status":"online","busy":false}`}
		c, paths, _ := versionClient(t, testOrg, empty, empty, limitsAnswer(coreLimit), online)
		watchLimits(t, c)
		synctest.Wait()

		_, err := c.RunnerConnection(t.Context(), "r1", 42)
		if !errors.Is(err, types.ErrProviderUnavailable) {
			t.Errorf("Expected that GitHub is not available, got %v", err)
		}
		if refusal, ok := AsRefusal(err); !ok || !refusal.Limited {
			t.Errorf("Expected a rate limit, got %+v", refusal)
		}
		if _, err := c.runnerVersionEnd(t.Context(), "2.339.1"); err == nil || errors.Is(err, errNoVersionDates) {
			t.Errorf("Expected an error that is not about the version, got %v", err)
		}

		// The limits are read all the same, and show that there are requests again
		time.Sleep(2*limitsInterval + time.Second)
		synctest.Wait()
		if got, err := c.RunnerConnection(t.Context(), "r1", 42); got != types.ConnectionOnline || err != nil {
			t.Errorf("Expected an answer, got %s, %v", got, err)
		}
		limits := "GET /rate_limit"
		if want := []string{limits, limits, limits, "GET /orgs/o/actions/runners/42"}; !slices.Equal(*paths, want) {
			t.Errorf("Expected no other requests than %v, got %v", want, *paths)
		}
	})
}

// A GitHub that does not answer has no metrics, and does not keep the server from
// stopping.
func TestWatchRateLimits_NoAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := &syncBuffer{}
		c, err := newClient(config.GitHubConfig{AppID: 1, InstallationID: 2, PrivateKey: testPrivateKey(t), Scope: testOrg.Scope},
			&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				<-r.Context().Done()
				return nil, r.Context().Err()
			})}, &http.Client{}, metrics.New(), logging.NewWithOutput("info", logs))
		if err != nil {
			t.Fatal(err)
		}
		watchLimits(t, c)
		time.Sleep(9 * time.Second)
		metricstest.Gather(t, c.metrics).Check(t, "arvm_github_rate", metricstest.Series{})
		if logs.String() != "" {
			t.Errorf("Expected to wait, got %s", logs)
		}
		time.Sleep(2 * time.Second)
		if !strings.Contains(logs.String(), `"level":"warn"`) {
			t.Errorf("Expected a warning, got %s", logs)
		}
	})
}
