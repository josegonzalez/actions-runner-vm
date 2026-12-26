package github

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset"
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

func readLimits(t *testing.T, c *Client) error {
	_, err := c.rateLimits(t.Context())
	return err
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
	used := answer{status: 403, body: `{}`, header: map[string]string{"X-RateLimit-Remaining": "0"}}
	reset := func(at string) answer {
		t.Helper()
		end, err := time.Parse(time.RFC3339, at)
		if err != nil {
			t.Fatal(err)
		}
		return answer{status: 403, body: `{}`, header: map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": strconv.FormatInt(end.Unix(), 10)}}
	}
	tooMany := func(remaining, wait string) answer {
		a := reset("2026-12-25T12:30:00Z")
		a.status, a.header["X-RateLimit-Remaining"] = 429, remaining
		if wait != "" {
			a.header["Retry-After"] = wait
		}
		return a
	}
	wait := answer{status: 403, body: `{}`, header: map[string]string{"Retry-After": "3600"}}
	date := answer{status: 429, body: `{}`, header: map[string]string{"Retry-After": "Fri, 25 Dec 2026 14:00:00 GMT"}}
	for _, tt := range []struct {
		name    string
		answers []answer
		minutes []int                // When each request is sent
		want    []metricstest.Series // After each, until the next one
		logs    []string             // The levels
	}{
		{"both", []answer{all}, []int{0, 1, 2}, []metricstest.Series{both, both, both}, nil},
		{"one is missing", []answer{all, limitsAnswer(coreLimit)}, []int{0, 1}, []metricstest.Series{both, core}, nil},
		{"outage", []answer{all, failed, failed, all, failed}, []int{0, 1, 3, 7, 8}, []metricstest.Series{both, none, none, both, none}, []string{"warn"}},
		{"long outage", []answer{failed}, []int{0, 2, 6, 14, 30, 62, 122, 182}, slices.Repeat([]metricstest.Series{none}, 8), []string{"warn"}},
		{"no limits", []answer{missing}, []int{0, 2, 6}, []metricstest.Series{none, none, none}, []string{"info"}},
		{"only used up", []answer{used, used, all}, []int{0, 1, 2}, []metricstest.Series{none, none, both}, []string{"warn"}},
		{"used up until a time", []answer{reset("2026-12-25T12:30:00Z"), all}, []int{0, 30, 31}, []metricstest.Series{none, both, both}, []string{"warn"}},
		{"used up with status 429", []answer{tooMany("0", ""), all}, []int{0, 30, 31}, []metricstest.Series{none, both, both}, []string{"warn"}},
		{"used up with status 429 and a time", []answer{tooMany("0", "600"), all}, []int{0, 10, 11}, []metricstest.Series{none, both, both}, []string{"warn"}},
		{"status 429, not used up", []answer{tooMany("1", ""), all}, []int{0, 2, 3}, []metricstest.Series{none, both, both}, []string{"warn"}},
		{"failure after used up", []answer{reset("2026-12-25T12:50:00Z"), failed, all}, []int{0, 50, 52, 53}, []metricstest.Series{none, none, both, both}, []string{"warn"}},
		{"used up for long", []answer{reset("2026-12-25T18:00:00Z"), all}, []int{0, 60, 61}, []metricstest.Series{none, both, both}, []string{"warn"}},
		{"used up until now", []answer{reset("2026-12-25T11:59:00Z"), all}, []int{0, 1, 2}, []metricstest.Series{none, both, both}, []string{"warn"}},
		{"used up after an outage", []answer{failed, failed, used, used, all}, []int{0, 2, 6, 7, 8}, []metricstest.Series{none, none, none, none, both}, []string{"warn"}},
		{"asked to wait", []answer{wait, all}, []int{0, 60, 61}, []metricstest.Series{none, both, both}, []string{"warn"}},
		{"asked to wait until a date", []answer{date, all}, []int{0, 120, 121}, []metricstest.Series{none, both, both}, []string{"warn"}},
		{"no resources", []answer{{status: 200, body: `{}`}}, []int{0}, []metricstest.Series{none}, []string{"warn"}},
		{"not from GitHub", []answer{{status: 200, body: `<html>`}}, []int{0}, []metricstest.Series{none}, []string{"warn"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, _, logs := versionClient(t, testOrg, tt.answers...)
				watchLimits(t, c)
				for minute, sent := 0, 0; minute <= tt.minutes[len(tt.minutes)-1]; minute++ {
					if tt.minutes[sent] == minute {
						sent++
					}
					time.Sleep(time.Minute / 2)
					synctest.Wait()
					if got := limitRequests(t, c); got != sent {
						t.Fatalf("Expected %d requests after %d minutes, got %d", sent, minute, got)
					}
					metricstest.Gather(t, c.metrics).Check(t, "arvm_github_rate", tt.want[sent-1])
					time.Sleep(time.Minute / 2)
				}
				if got := logLevels(logs); !slices.Equal(got, tt.logs) {
					t.Errorf("Expected %v, got %s", tt.logs, logs)
				}
			})
		})
	}
}

// limitRequests returns how many requests for the limits were sent.
func limitRequests(t *testing.T, c *Client) int {
	t.Helper()
	sent := 0.0
	for name, value := range metricstest.Gather(t, c.metrics) {
		if strings.HasPrefix(name, "arvm_github_requests_total{") && strings.Contains(name, `endpoint="rate_limit",method="GET"`) {
			sent += value
		}
	}
	return int(sent)
}

// logLevels returns the level of each line.
func logLevels(logs *syncBuffer) (levels []string) {
	for line := range strings.Lines(logs.String()) {
		_, level, _ := strings.Cut(line, `"level":"`)
		level, _, _ = strings.Cut(level, `"`)
		levels = append(levels, level)
	}
	return levels
}

func TestWatchRateLimits_WarnsOncePerHour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		message := strings.Repeat("x", 10_000)
		every := slices.Repeat([]answer{{status: 500, body: `{"message":"` + message + `"}`}, limitsAnswer(coreLimit)}, 100)
		c, _, logs := versionClient(t, testOrg, every...)
		watchLimits(t, c)
		time.Sleep(3*time.Hour - time.Minute/2)
		requests := limitRequests(t, c)
		if got := logLevels(logs); requests < 100 || !slices.Equal(got, []string{"warn", "warn", "warn"}) {
			t.Errorf("Expected a warning per hour, got %v after %d requests", got, requests)
		}
		if got := len(logs.String()); got > 3*(maxLoggedError+500) {
			t.Errorf("Expected a short text, got %d characters", got)
		}
	})
}

// An order to wait counts for this request too if another one got it.
func TestWatchRateLimits_OtherRequestHasToWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _, logs := versionClient(t, testOrg, limitsAnswer(coreLimit),
			answer{status: 429, body: `{}`, header: map[string]string{"Retry-After": "1800"}}, limitsAnswer(coreLimit))
		watchLimits(t, c)
		time.Sleep(30 * time.Second)
		if _, err := c.RunnerConnection(t.Context(), "r1", 42); !errors.Is(err, types.ErrProviderUnavailable) {
			t.Errorf("Expected that GitHub refuses the request, got %v", err)
		}
		time.Sleep(29 * time.Minute)
		synctest.Wait()
		if got := limitRequests(t, c); got != 1 {
			t.Errorf("Expected no request during the wait, got %d", got)
		}
		metricstest.Gather(t, c.metrics).Check(t, "arvm_github_rate", metricstest.Series{})
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if got := metricstest.Gather(t, c.metrics)[`arvm_github_rate_limit{resource="core",scope="o"}`]; got != 5000 {
			t.Errorf("Expected the metrics to be back, got %v", got)
		}
		if got := logs.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, `"level":"info"`) || !strings.Contains(got, "GitHub asked arvm to wait") {
			t.Errorf("Expected one line about the wait, got %s", got)
		}
	})
}

// A short wait is not worth a line, and a longer one gets one line even if GitHub asks
// for more time during it. The next one gets its own, but not within an hour.
func TestWatchRateLimits_LogsLongWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _, logs := versionClient(t, testOrg, limitsAnswer(coreLimit))
		watchLimits(t, c)
		ask := func(seconds string) {
			c.waits.note(&http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {seconds}}})
		}
		for _, tt := range []struct {
			seconds string
			pass    time.Duration
			want    int
		}{{"90", 2 * time.Minute, 0}, {"600", 5 * time.Minute, 1}, {"600", 12 * time.Minute, 1},
			{"600", 12 * time.Minute, 1}, {"14400", 20 * time.Minute, 1}, {"0", 20 * time.Minute, 2}, {"0", 5 * time.Hour, 2}, {"600", 5 * time.Minute, 3}} {
			time.Sleep(time.Second)
			ask(tt.seconds)
			time.Sleep(tt.pass)
			synctest.Wait()
			if got := strings.Count(logs.String(), "\n"); got != tt.want {
				t.Errorf("Expected %d lines, got %s", tt.want, logs)
			}
		}
	})
}

// A strange time must not keep the REST client from sending requests for years.
func TestLimitTimes_RESTClient(t *testing.T) {
	const day = 24 * time.Hour
	secondary := `{"documentation_url":"https://docs.github.com/#secondary-rate-limits"}`
	online := `{"id":42,"name":"r1","status":"online","busy":false}`
	for _, tt := range []struct {
		name    string
		refused answer
		wait    time.Duration
	}{
		{"negative", answer{403, secondary, map[string]string{"Retry-After": "-10000000000"}}, 0},
		{"negative, no integer", answer{403, secondary, map[string]string{"Retry-After": "-99999999999999999999"}}, 0},
		{"negative, with a reset", answer{403, secondary, map[string]string{"Retry-After": "-5", "X-RateLimit-Remaining": "10", "X-RateLimit-Reset": "1798201800"}}, 30 * time.Minute},
		{"three years", answer{403, secondary, map[string]string{"Retry-After": "99999999"}}, day},
		{"overflow", answer{403, secondary, map[string]string{"Retry-After": "10000000000"}}, day},
		{"no integer", answer{403, secondary, map[string]string{"Retry-After": "99999999999999999999"}}, day},
		{"used up", answer{403, `{}`, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "32503680000"}}, day},
		{"used up, no integer", answer{403, `{}`, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "99999999999999999999"}}, day},
		{"used up, negative", answer{403, `{}`, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "-9223372036854775808"}}, 0},
		{"used up, soon", answer{403, `{}`, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "1798201800"}}, 30 * time.Minute},
		{"secondary, only a reset", answer{403, secondary, map[string]string{"X-RateLimit-Reset": "32503680000"}}, day},
		{"no error, only a reset", answer{200, online, map[string]string{"X-RateLimit-Reset": "32503680000"}}, day},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, paths, _ := versionClient(t, testOrg, tt.refused, answer{status: 200, body: online})
				ask := func() (types.Connection, error) { return c.RunnerConnection(t.Context(), "r1", 42) }
				if _, err := ask(); (err == nil) != (tt.refused.status == 200) {
					t.Errorf("Unexpected result: %v", err)
				}
				if tt.wait > 0 {
					time.Sleep(tt.wait - time.Minute)
					if _, err := ask(); err == nil || len(*paths) != 1 {
						t.Errorf("Expected no request during the wait, got %d, %v", len(*paths), err)
					}
				}
				time.Sleep(time.Minute + time.Second)
				if got, err := ask(); got != types.ConnectionOnline || err != nil {
					t.Errorf("Expected an answer after %s, got %s, %v", tt.wait, got, err)
				}
				time.Sleep(restTimeout) // The HTTP client keeps a timer after an error
			})
		})
	}
}

// The scale set client checks these times itself, so it gets them as GitHub sent them.
func TestLimitTimes_ScaleSetClient(t *testing.T) {
	reset := strconv.FormatInt(time.Now().Add(30*time.Minute).Unix(), 10)
	for _, tt := range []struct {
		value, reset string
		want, waits  time.Duration
	}{
		{"-5", reset, 30 * time.Minute, 0},
		{"99999999999", "", 0, 24 * time.Hour},
	} {
		c, err := newClient(config.GitHubConfig{AppID: 1, InstallationID: 2, PrivateKey: testPrivateKey(t), Scope: testOrg.Scope}, &http.Client{},
			&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				header := http.Header{}
				header.Set("Retry-After", tt.value)
				if tt.reset != "" {
					header.Set("X-RateLimit-Remaining", "0")
					header.Set("X-RateLimit-Reset", tt.reset)
				}
				return &http.Response{StatusCode: http.StatusForbidden, Header: header, Body: http.NoBody, Request: r}, nil
			})}, metrics.New(), logging.New("fatal"))
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.RunnerExists(t.Context(), "r1")
		var limit *scaleset.RateLimitError
		if !errors.As(err, &limit) {
			t.Fatalf("%s: expected a rate limit, got %v", tt.value, err)
		}
		near := func(got, want time.Duration) bool { return got <= want && got > want-time.Minute }
		if !near(limit.RetryAfter, tt.want) || !near(max(0, c.waits.left()), tt.waits) {
			t.Errorf("%s: expected to wait for %s, and %s for the metrics, got %s and %s", tt.value, tt.want, tt.waits, limit.RetryAfter, c.waits.left())
		}
	}
}

// The scale set client's requests go to GitHub too.
func TestWatchRateLimits_ScaleSetRequestHasToWait(t *testing.T) {
	c, err := newClient(config.GitHubConfig{AppID: 1, InstallationID: 2, PrivateKey: testPrivateKey(t), Scope: testOrg.Scope}, &http.Client{},
		&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{"Retry-After": {"1800"}}, Body: http.NoBody, Request: r}, nil
		})}, metrics.New(), logging.New("fatal"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.RunnerExists(t.Context(), "r1"); err == nil {
		t.Error("Expected an error")
	}
	if left := c.waits.left(); left < 29*time.Minute || left > 30*time.Minute {
		t.Errorf("Expected to wait for 30 minutes, got %s", left)
	}
}

// Without a token, arvm must not ask for a new one every minute.
func TestWatchRateLimits_NoToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := 0
		c := limitsClient(t, &syncBuffer{}, func(r *http.Request) (*http.Response, error) {
			requests++
			return &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
		})
		watchLimits(t, c)
		time.Sleep(time.Hour)
		synctest.Wait()
		if requests != 5 {
			t.Errorf("Expected 5 requests in an hour, got %d", requests)
		}
	})
}

func TestAskedWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tt := range []struct {
			status int
			value  string
			want   time.Duration
		}{
			{429, "60", time.Minute},
			{503, "60", time.Minute},
			{403, time.Now().Add(time.Hour).UTC().Format(http.TimeFormat), time.Hour},
			{403, "99999999999", 24 * time.Hour}, {403, "99999999999999999999", 24 * time.Hour},
			{403, "-10000000000", 0}, {403, "-99999999999999999999", 0},
			{403, "Fri, 25 Dec 2099 14:00:00 GMT", 24 * time.Hour},
			{403, "-60", 0}, {403, "", 0}, {403, "soon", 0}, {200, "60", 0},
		} {
			w := &askedWait{}
			w.note(&http.Response{StatusCode: tt.status, Header: http.Header{"Retry-After": {tt.value}}})
			if got := max(0, w.left()); got != tt.want {
				t.Errorf("%d, %q: expected %s, got %s", tt.status, tt.value, tt.want, got)
			}
			w.note(&http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"1"}}})
			if got := w.left(); got != max(tt.want, time.Second) {
				t.Errorf("%d, %q: expected a shorter wait to change nothing, got %s", tt.status, tt.value, got)
			}
		}
	})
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

// The REST client refuses requests by itself after an answer that said that none are left.
// That is like an answer of GitHub that refuses them, and ends with the limit.
func TestWatchRateLimits_NoneLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reset := time.Date(2026, 12, 25, 12, 30, 0, 0, time.UTC).Unix()
		online := answer{status: 200, body: `{"id":42,"name":"r1","status":"online","busy":false}`}
		last := online
		last.header = map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "0", "X-RateLimit-Reset": strconv.FormatInt(reset, 10)}
		empty := limitsAnswer(fmt.Sprintf(`,"core":{"limit":5000,"remaining":0,"reset":%d}`, reset))
		c, paths, _ := versionClient(t, testOrg, empty, last, limitsAnswer(coreLimit), online)
		if err := readLimits(t, c); err != nil {
			t.Fatal(err)
		}

		// What the limits say does not keep requests from being sent
		if got, err := c.RunnerConnection(t.Context(), "r1", 42); got != types.ConnectionOnline || err != nil {
			t.Errorf("Expected an answer, got %s, %v", got, err)
		}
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

		// The limits are read all the same, and do not change what the REST client knows
		if err := readLimits(t, c); err != nil {
			t.Fatal(err)
		}
		if _, err := c.RunnerConnection(t.Context(), "r1", 42); !errors.Is(err, types.ErrProviderUnavailable) {
			t.Errorf("Expected that GitHub is not available, got %v", err)
		}
		time.Sleep(31 * time.Minute)
		if got, err := c.RunnerConnection(t.Context(), "r1", 42); got != types.ConnectionOnline || err != nil {
			t.Errorf("Expected an answer, got %s, %v", got, err)
		}
		limits, runner := "GET /rate_limit", "GET /orgs/o/actions/runners/42"
		if want := []string{limits, runner, limits, runner}; !slices.Equal(*paths, want) {
			t.Errorf("Expected the requests %v, got %v", want, *paths)
		}
	})
}

// limitsClient returns a client that sends the requests of its REST API to answer.
func limitsClient(t *testing.T, logs *syncBuffer, answer roundTripFunc) *Client {
	t.Helper()
	c, err := newClient(config.GitHubConfig{AppID: 1, InstallationID: 2, PrivateKey: testPrivateKey(t), Scope: testOrg.Scope},
		&http.Client{Transport: answer}, &http.Client{}, metrics.New(), logging.NewWithOutput("info", logs))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A GitHub that does not answer has no metrics, and does not keep the server from
// stopping.
func TestWatchRateLimits_NoAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := &syncBuffer{}
		c := limitsClient(t, logs, func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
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

// A request that ends since the server stops is not a failure.
func TestWatchRateLimits_Stop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := &syncBuffer{}
		requests := 0
		c := limitsClient(t, logs, func(r *http.Request) (*http.Response, error) {
			body := `{"token":"t","expires_at":"2100-01-01T00:00:00Z"}`
			if strings.HasSuffix(r.URL.Path, "/rate_limit") {
				if requests++; requests > 1 {
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				body = limitsAnswer(coreLimit).body
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		})
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute+time.Second)
		defer cancel()
		c.WatchRateLimits(ctx)
		if requests != 2 || logs.String() != "" {
			t.Errorf("Expected to stop during the second request without a warning, got %d requests and %s", requests, logs)
		}
		if got := metricstest.Gather(t, c.metrics)[`arvm_github_rate_limit{resource="core",scope="o"}`]; got != 5000 {
			t.Errorf("Expected the metrics to stay, got %v", got)
		}
		time.Sleep(restTimeout) // The HTTP client keeps a timer after an error
	})
}
