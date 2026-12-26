package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics/metricstest"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

func scrape(t *testing.T, srv *Server, token string) metricstest.Series {
	t.Helper()
	w := send(srv, http.MethodGet, "/api/v1/metrics", token, "")
	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d: %s", w.Code, w.Body)
	}
	return metricstest.Parse(t, w.Body)
}

func runnerSeries(pool string, counts map[string]float64) metricstest.Series {
	series := metricstest.Series{}
	for _, state := range []string{"pending", "provisioning", "registering", "idle", "busy", "kept", "terminating", "failed"} {
		series[fmt.Sprintf(`arvm_runners{pool=%q,state=%q}`, pool, state)] = counts[state]
	}
	return series
}

func TestMetrics_State(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	got := scrape(t, srv, "")
	got.Check(t, "arvm_runners", runnerSeries("test-pool", nil))
	got.Check(t, "arvm_pool", metricstest.Series{
		`arvm_pool_enabled{pool="test-pool"}`:     1,
		`arvm_pool_max_runners{pool="test-pool"}`: 10,
	})
	got.Check(t, "arvm_queue", metricstest.Series{"arvm_queue_size": 0})
	got.Check(t, "arvm_active", metricstest.Series{"arvm_active_jobs": 0})

	for i, r := range []store.Runner{
		{PoolID: "test-pool", State: "idle"},
		{PoolID: "test-pool", State: "busy"},
		{PoolID: "test-pool", State: "busy"},
		{PoolID: "removed", State: "busy"},
	} {
		r.ID = fmt.Sprint(i)
		r.Name = r.ID
		if err := s.CreateRunner(&r); err != nil {
			t.Fatal(err)
		}
	}
	// No capacity, so that this only sets the demand
	if err := srv.poolMgr.Disable("test-pool"); err != nil {
		t.Fatal(err)
	}
	if err := srv.dispatcher.Converge(context.Background(), srv.poolMgr.Groups()[0], dispatcher.Demand{Assigned: 5, Running: 2}, nil); err != nil {
		t.Fatal(err)
	}

	got = scrape(t, srv, "")
	want := runnerSeries("test-pool", map[string]float64{"idle": 1, "busy": 2})
	want[`arvm_runners{pool="removed",state="busy"}`] = 1
	got.Check(t, "arvm_runners", want)
	got.Check(t, "arvm_pool_enabled", metricstest.Series{`arvm_pool_enabled{pool="test-pool"}`: 0})
	got.Check(t, "arvm_queue", metricstest.Series{"arvm_queue_size": 3})
	got.Check(t, "arvm_active", metricstest.Series{"arvm_active_jobs": 2})
}

func TestMetrics_DatabaseError(t *testing.T) {
	srv, s := setupTestServer(t)
	if _, err := s.DB().Exec("ALTER TABLE runners RENAME TO hidden"); err != nil {
		t.Fatal(err)
	}
	w := send(srv, http.MethodGet, "/api/v1/metrics", "", "")
	if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "arvm_queue_size") {
		t.Errorf("Expected only an error, got %d: %s", w.Code, w.Body)
	}

	if _, err := s.DB().Exec("ALTER TABLE hidden RENAME TO runners"); err != nil {
		t.Fatal(err)
	}
	scrape(t, srv, "")
	s.Close()
}

func TestMetrics_Auth(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()
	_, read := createToken(t, s, store.ScopeRead)

	for mode, status := range map[string]int{"none": http.StatusOK, "optional": http.StatusOK, "required": http.StatusUnauthorized} {
		srv.cfg.Auth.Mode = mode
		if w := send(srv, http.MethodGet, "/api/v1/metrics", "", ""); w.Code != status {
			t.Errorf("%s: expected %d without a token, got %d", mode, status, w.Code)
		}
		scrape(t, srv, read)
	}
	if got := scrape(t, srv, read)[`arvm_api_requests_total{code="401",method="GET",path="/api/v1/metrics"}`]; got != 1 {
		t.Errorf("Expected the rejected request to be counted, got %v", got)
	}
}

func TestMetrics_RequestLabels(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()

	for i := range 20 {
		send(srv, http.MethodGet, fmt.Sprintf("/api/v1/runners/%d", i), "", "")
		send(srv, http.MethodGet, fmt.Sprintf("/unknown/%d", i), "", "")
		send(srv, fmt.Sprintf("METHOD%d", i), "/health", "", "")
	}
	send(srv, http.MethodPut, "/health", "", "")
	send(srv, http.MethodGet, "//health", "", "")
	send(srv, http.MethodPost, "/api/v1/pools/test-pool/disable", "", "")

	got := scrape(t, srv, "")
	got.Check(t, "arvm_api_requests_total", metricstest.Series{
		`arvm_api_requests_total{code="404",method="GET",path="/api/v1/runners/{id}"}`:          20,
		`arvm_api_requests_total{code="404",method="GET",path="unmatched"}`:                     20,
		`arvm_api_requests_total{code="405",method="other",path="unmatched"}`:                   20,
		`arvm_api_requests_total{code="405",method="PUT",path="unmatched"}`:                     1,
		`arvm_api_requests_total{code="301",method="GET",path="unmatched"}`:                     1,
		`arvm_api_requests_total{code="204",method="POST",path="/api/v1/pools/{name}/disable"}`: 1,
	})
	if n := got[`arvm_api_request_duration_seconds_count{method="GET",path="/api/v1/runners/{id}"}`]; n != 20 {
		t.Errorf("Expected 20 durations, got %v", n)
	}
}

func TestMetrics_FollowingLogsHasNoDuration(t *testing.T) {
	const (
		requests  = `arvm_api_requests_total{code="200",method="GET",path="/api/v1/runners/{id}/logs"}`
		durations = `arvm_api_request_duration_seconds_count{method="GET",path="/api/v1/runners/{id}/logs"}`
	)
	srv, _, b := setupLogs(t)
	b.Append("hello\n")
	url := serve(t, srv)

	resp, err := http.Get(url + "/api/v1/runners/r1/logs")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	// This only returns if the response is streamed
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	follow(t, ctx, url, "[runner] hello\n")
	cancel()

	deadline := time.Now().Add(10 * time.Second)
	for {
		got := scrape(t, srv, "")
		if got[requests] == 2 {
			if got[durations] != 1 {
				t.Errorf("Expected only the first request to have a duration, got %v", got[durations])
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Expected 2 requests, got %v", got[requests])
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestResponseWriter_Status(t *testing.T) {
	for name, tt := range map[string]struct {
		write func(w http.ResponseWriter)
		want  int
	}{
		"nothing":    {func(w http.ResponseWriter) {}, http.StatusOK},
		"body":       {func(w http.ResponseWriter) { fmt.Fprint(w, "x"); w.WriteHeader(http.StatusTeapot) }, http.StatusOK},
		"first wins": {func(w http.ResponseWriter) { w.WriteHeader(http.StatusTeapot); w.WriteHeader(http.StatusOK) }, http.StatusTeapot},
	} {
		w := &responseWriter{ResponseWriter: httptest.NewRecorder()}
		tt.write(w)
		if w.status() != tt.want {
			t.Errorf("%s: expected %d, got %d", name, tt.want, w.status())
		}
	}
}

// When the runners cannot be counted, the other state is still collected.
func TestStateCollector_CountFails(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()
	if _, err := s.DB().Exec("ALTER TABLE runners RENAME TO hidden"); err != nil {
		t.Fatal(err)
	}

	ch := make(chan prometheus.Metric, 100)
	(&stateCollector{store: s, poolMgr: srv.poolMgr, dispatcher: srv.dispatcher, lastResponse: srv.lastGitHubResponse}).Collect(ch)
	close(ch)

	valid := map[*prometheus.Desc]int{}
	invalid := map[*prometheus.Desc]int{}
	for m := range ch {
		if err := m.Write(&dto.Metric{}); err != nil {
			invalid[m.Desc()]++
		} else {
			valid[m.Desc()]++
		}
	}
	for _, desc := range []*prometheus.Desc{queueSizeDesc, activeJobsDesc, poolEnabledDesc, poolMaxRunnersDesc} {
		if valid[desc] != 1 {
			t.Errorf("Expected %s once, got %d", desc, valid[desc])
		}
	}
	if invalid[runnersDesc] != 1 || valid[runnersDesc] != 0 || len(invalid) != 1 {
		t.Errorf("Expected only arvm_runners to be invalid, got %v valid and %v invalid", valid, invalid)
	}
}
