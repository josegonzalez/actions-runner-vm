package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// tooLong is the longest time in seconds that the scale set client accepts, about
// 292 years.
const tooLong = "9223372036"

func rateLimited(status int, retryAfter string) answer {
	return answer{status: status, body: `{}`, header: map[string]string{"Retry-After": retryAfter}}
}

// limitedAPI is a server with one scale set, whose answers a test can replace.
type limitedAPI struct {
	token    func() answer // For the installation token. The usual one without a status
	messages func() answer
	jit      func() answer
	assigned int // Jobs when a session starts
}

// client returns a real client of the server that logs to the returned buffer.
func (a limitedAPI) client(t *testing.T) (*Client, *logging.Logger, *syncBuffer) {
	t.Helper()
	mux := newScaleSetMux()
	reply := func(pattern string, usual answer, replaced func() answer) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if replaced != nil {
				if got := replaced(); got.status != 0 {
					got.write(w)
					return
				}
			}
			usual.write(w)
		})
	}
	const scaleSets = "/tenant/_apis/runtime/runnerscalesets"
	reply("POST /api/v3/app/installations/2/access_tokens", answer{status: 201, body: `{"token":"t","expires_at":"2100-01-01T00:00:00Z"}`}, a.token)
	reply("GET "+scaleSets, answer{status: 200, body: `{"count":1,"value":[{"id":1,"name":"other","runnerSetting":{"disableUpdate":true}}]}`}, nil)
	reply("DELETE "+scaleSets+"/1/sessions/{id}", answer{status: 204}, nil)
	reply("POST "+scaleSets+"/1/generatejitconfig", answer{status: 200, body: `{"runner":{"id":42},"encodedJITConfig":"x"}`}, a.jit)
	mux.HandleFunc("POST "+scaleSets+"/1/sessions", func(w http.ResponseWriter, r *http.Request) {
		answer{status: 200, body: fmt.Sprintf(`{"sessionId":"6c1f2e9d-7b34-4f0b-8a57-5b0e3c1a92d4","messageQueueUrl":%q,"messageQueueAccessToken":"t","statistics":{"totalAssignedJobs":%d}}`,
			serverURL(r)+"/tenant/messages", a.assigned)}.write(w)
	})
	mux.HandleFunc("GET /tenant/messages", func(w http.ResponseWriter, r *http.Request) {
		if a.messages != nil {
			if got := a.messages(); got.status != 0 {
				got.write(w)
				return
			}
		}
		select { // There are no messages
		case <-time.After(50 * time.Millisecond):
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusAccepted)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	logs := &syncBuffer{}
	log := logging.NewWithOutput("warn", logs)
	c, err := NewClient(testConfig(t, srv.URL), metrics.New(), log)
	if err != nil {
		t.Fatal(err)
	}
	return c, log, logs
}

func startReal(t *testing.T, c *Client, groups []pool.Group, d Dispatcher, log *logging.Logger) *Listener {
	t.Helper()
	l := NewListener(c, "arvm", groups, d, &fakeJobs{}, log)
	l.minBackoff, l.convergeInterval = 10*time.Millisecond, 5*time.Millisecond
	if err := l.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Stop)
	return l
}

func TestLongRateLimit_Messages(t *testing.T) {
	var polls atomic.Int32
	c, log, logs := limitedAPI{messages: func() answer {
		polls.Add(1)
		return rateLimited(http.StatusTooManyRequests, tooLong)
	}}.client(t)
	startReal(t, c, []pool.Group{testGroup}, &fakeDispatcher{}, log)

	eventually(t, "the wait", func() bool { return strings.Contains(logs.String(), `"retry_in":3600000,`) })
	if got := polls.Load(); got != 1 {
		t.Errorf("Expected one request for messages, got %d", got)
	}
}

// All pools share the token, so one that waits for it would stop all of them.
func TestLongRateLimit_Token(t *testing.T) {
	c, log, logs := limitedAPI{token: func() answer { return rateLimited(http.StatusTooManyRequests, tooLong) }}.client(t)
	startReal(t, c, []pool.Group{{Labels: []string{"first"}}, {Labels: []string{"second"}}}, &fakeDispatcher{}, log)

	for _, label := range []string{"first", "second"} {
		eventually(t, "the wait of "+label, func() bool {
			for line := range strings.Lines(logs.String()) {
				if strings.Contains(line, `"labels":["`+label+`"]`) && strings.Contains(line, `"retry_in":3600000,`) {
					return true
				}
			}
			return false
		})
	}
}

func TestShortRateLimit_Messages(t *testing.T) {
	var polls atomic.Int32
	times := make(chan time.Time, 2)
	c, log, logs := limitedAPI{messages: func() answer {
		n := polls.Add(1)
		if n <= 2 {
			times <- time.Now()
		}
		if n == 1 {
			return rateLimited(http.StatusTooManyRequests, "1")
		}
		return answer{}
	}}.client(t)
	startReal(t, c, []pool.Group{testGroup}, &fakeDispatcher{}, log)

	eventually(t, "another request", func() bool { return polls.Load() > 2 })
	if first, second := <-times, <-times; second.Sub(first) < time.Second {
		t.Errorf("Expected a wait of at least a second, got %s", second.Sub(first))
	}
	if logs.String() != "" {
		t.Errorf("Expected the client to wait by itself, got %s", logs)
	}
}

// jitCreator creates runners that only need a JIT config.
type jitCreator struct{ created, registered atomic.Int32 }

func (c *jitCreator) CreateRunner(ctx context.Context, _ string, jit types.JITConfigurer) (string, error) {
	c.created.Add(1)
	if _, err := jit(ctx, "r1"); err != nil {
		return "r1", nil // The runner manager handles this in the background
	}
	c.registered.Add(1)
	return "r1", nil
}

// testClock is a clock that a test can move forward.
type testClock struct{ skipped atomic.Int64 }

func (c *testClock) now() time.Time { return time.Now().Add(time.Duration(c.skipped.Load())) }

func (c *testClock) skip(d time.Duration) { c.skipped.Add(int64(d)) }

func TestLongRateLimit_CreateRunner(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var requests atomic.Int32
			c, log, logs := limitedAPI{assigned: 1, jit: func() answer {
				if requests.Add(1) == 1 {
					return rateLimited(status, tooLong)
				}
				return answer{}
			}}.client(t)

			s, err := store.New(filepath.Join(t.TempDir(), "test.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			pools := pool.NewManager([]config.PoolConfig{{Name: "a", Labels: []string{"linux"}, MaxRunners: 1}}, s, log)
			creator := &jitCreator{}
			d := &countingDispatcher{Dispatcher: dispatcher.New(1, creator, pools, log)}
			clock := &testClock{}
			l := NewListener(c, "arvm", pools.Groups(), d, &fakeJobs{}, log)
			l.convergeInterval, l.newRunners.now = 5*time.Millisecond, clock.now
			if err := l.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(l.Stop)

			eventually(t, "the wait", func() bool { return strings.Contains(logs.String(), `"retry_in":3600000,`) })
			calls := d.calls.Load()
			eventually(t, "more attempts", func() bool { return d.calls.Load() > calls+10 })
			clock.skip(50 * time.Minute)
			calls = d.calls.Load()
			eventually(t, "more attempts", func() bool { return d.calls.Load() > calls+10 })
			if created, sent := creator.created.Load(), requests.Load(); created != 1 || sent != 1 {
				t.Errorf("Expected one runner and one request until the wait is over, got %d and %d", created, sent)
			}
			if got := d.GetQueueSize(); got != 1 {
				t.Errorf("Expected the waiting job to be counted, got %d", got)
			}

			clock.skip(11 * time.Minute)
			eventually(t, "a runner", func() bool { return creator.registered.Load() > 0 })
		})
	}
}

// countingDispatcher counts how often it is asked to create runners.
type countingDispatcher struct {
	*dispatcher.Dispatcher
	calls atomic.Int32
}

func (d *countingDispatcher) Converge(ctx context.Context, g pool.Group, demand dispatcher.Demand, jit types.JITConfigurer) error {
	d.calls.Add(1)
	return d.Dispatcher.Converge(ctx, g, demand, jit)
}

// Runners whose instance is already being created when the wait starts would ask
// for their JIT config later.
func TestLongRateLimit_RunnersInProgress(t *testing.T) {
	var requests atomic.Int32
	c, log, _ := limitedAPI{assigned: 1, jit: func() answer {
		requests.Add(1)
		return rateLimited(http.StatusTooManyRequests, tooLong)
	}}.client(t)
	d := &fakeDispatcher{}
	startReal(t, c, []pool.Group{testGroup}, d, log)
	eventually(t, "demand", func() bool { return d.count(dispatcher.Demand{Assigned: 1}) > 0 })
	d.mu.Lock()
	jit := d.jit
	d.mu.Unlock()

	for range 3 {
		var limit *scaleset.RateLimitError
		if _, err := jit(context.Background(), "r1"); !errors.As(err, &limit) || limit.RetryAfter <= 0 {
			t.Errorf("Expected a rate limit, got %v", err)
		}
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("Expected one request, got %d", got)
	}
}

func TestLongRateLimit_ExistingRunners(t *testing.T) {
	var requests atomic.Int32
	c := newScaleSetClient(t, func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			rateLimited(http.StatusTooManyRequests, "120").write(w)
			return
		}
		answer{status: http.StatusOK, body: `{"count":0,"value":[]}`}.write(w)
	})
	clock := &testClock{}
	c.runnerRequests.now = clock.now

	exists := func() error {
		_, err := c.RunnerExists(context.Background(), "r1")
		return err
	}
	remove := func() error {
		_, err := c.RemoveUnlessBusy(context.Background(), "r1", 42)
		return err
	}
	for _, request := range []func() error{exists, remove, exists} {
		// The runner may have a job, and requests for other runners would fail too
		if err := request(); !errors.Is(err, types.ErrProviderUnavailable) {
			t.Errorf("Expected ErrProviderUnavailable, got %v", err)
		}
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("Expected one request until the wait is over, got %d", got)
	}

	clock.skip(3 * time.Minute)
	for _, request := range []func() error{exists, remove} {
		if err := request(); err != nil {
			t.Errorf("Expected no error after the wait, got %v", err)
		}
	}
	if got := requests.Load(); got != 3 {
		t.Errorf("Expected two more requests, got %d", got)
	}
}

func TestRateLimit_RemovalOfRunner(t *testing.T) {
	var lookups, removals atomic.Int32
	c := newScaleSetClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			removals.Add(1)
			rateLimited(http.StatusTooManyRequests, tooLong).write(w)
			return
		}
		lookups.Add(1)
		answer{status: http.StatusOK, body: `{"count":1,"value":[{"id":42,"name":"r1"}]}`}.write(w)
	})
	for range 3 {
		if got, err := c.RemoveUnlessBusy(context.Background(), "r1", 42); got != "" || !errors.Is(err, types.ErrProviderUnavailable) {
			t.Errorf("Expected ErrProviderUnavailable, got %q and %v", got, err)
		}
	}
	if l, r := lookups.Load(), removals.Load(); l != 1 || r != 1 {
		t.Errorf("Expected one request of each kind, got %d and %d", l, r)
	}
}

// The scale set client repeats this request after a 403, since a registration
// token may not work at once. It would stop doing so for one with a rate limit if
// onRateLimit did not take care of it.
func TestRegistrationIsRepeated(t *testing.T) {
	for _, tt := range []struct {
		name       string
		retryAfter string
		works      bool
	}{
		{"short", "5", true},
		{"long", "61", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var refused atomic.Bool
			mux := newScaleSetMux()
			mux.HandleFunc("GET /tenant/_apis/distributedtask/pools/0/agents", func(w http.ResponseWriter, r *http.Request) {
				answer{status: http.StatusOK, body: `{"count":0,"value":[]}`}.write(w)
			})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/actions/runner-registration") && !refused.Swap(true) {
					rateLimited(http.StatusForbidden, tt.retryAfter).write(w)
					return
				}
				mux.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)
			c, err := NewClient(testConfig(t, srv.URL), metrics.New(), logging.New("error"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.RunnerExists(context.Background(), "r1"); (err == nil) != tt.works {
				t.Errorf("Expected works=%v, got %v", tt.works, err)
			}
		})
	}
}

func TestRetryConfig(t *testing.T) {
	retry := retryConfig()
	if usual := scaleset.DefaultRetryConfig(); retry.Max != usual.Max || retry.WaitMin != usual.WaitMin || retry.WaitMax != usual.WaitMax {
		t.Errorf("Expected the usual attempts, got %+v", retry)
	}

	for _, tt := range []struct {
		status     int
		retryAfter time.Duration
		want       bool
	}{
		{http.StatusTooManyRequests, 0, true},
		{http.StatusTooManyRequests, time.Minute, true},
		{http.StatusTooManyRequests, time.Minute + time.Second, false},
		{http.StatusForbidden, 0, false},
		{http.StatusForbidden, time.Second, false},
	} {
		wait, again := retry.OnRateLimit(context.Background(), &scaleset.RateLimitError{StatusCode: tt.status, RetryAfter: tt.retryAfter})
		if again != tt.want || wait != 0 {
			t.Errorf("%d after %s: expected %v, got %v after %s", tt.status, tt.retryAfter, tt.want, again, wait)
		}
	}

	for _, tt := range []struct {
		retryAfter string
		want       time.Duration
	}{{"45", 45 * time.Second}, {"60", time.Minute}, {tooLong, time.Minute}} {
		for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
			resp := &http.Response{StatusCode: status, Header: http.Header{"Retry-After": {tt.retryAfter}}}
			if got := retry.Backoff(retry.WaitMin, retry.WaitMax, 0, resp); got != tt.want {
				t.Errorf("%d after %s seconds: expected %s, got %s", status, tt.retryAfter, tt.want, got)
			}
		}
	}
}

// Requests that were sent before a wait started can still get an answer.
func TestRateLimit_Do(t *testing.T) {
	limited := func(wait time.Duration) error {
		return fmt.Errorf("failed: %w", &scaleset.RateLimitError{RetryAfter: wait})
	}
	for _, tt := range []struct {
		name          string
		first, second error // Of two requests at the same time
		want          time.Duration
	}{
		{"no error", nil, nil, 0},
		{"another error", errors.New("failed"), nil, 0},
		{"short", limited(maxClientWait), nil, 0},
		{"long", limited(10 * time.Minute), nil, 10 * time.Minute},
		{"too long", limited(3 * time.Hour), nil, maxRateLimitWait},
		{"shorter one later", limited(30 * time.Minute), limited(2 * time.Minute), 30 * time.Minute},
		{"longer one later", limited(2 * time.Minute), limited(30 * time.Minute), 30 * time.Minute},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newRateLimit("test", logging.New("error"))
			now := time.Now()
			l.now = func() time.Time { return now }

			if err := l.do(func() error {
				if err := l.do(func() error { return tt.first }); !errors.Is(err, tt.first) {
					t.Errorf("Expected %v, got %v", tt.first, err)
				}
				return tt.second
			}); !errors.Is(err, tt.second) {
				t.Errorf("Expected %v, got %v", tt.second, err)
			}

			var got time.Duration
			sent := false
			var limit *scaleset.RateLimitError
			if err := l.do(func() error { sent = true; return nil }); errors.As(err, &limit) {
				got = limit.RetryAfter
			}
			if got != tt.want || sent != (tt.want == 0) {
				t.Errorf("Expected a wait of %s, got %s and sent=%v", tt.want, got, sent)
			}
		})
	}
}
