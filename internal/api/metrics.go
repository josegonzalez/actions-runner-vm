package api

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"github.com/josegonzalez/actions-runner-vm/internal/dashboard"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/prometheus/client_golang/prometheus"
)

var (
	runnersDesc = prometheus.NewDesc("arvm_runners",
		"Runners that exist, by state.", []string{"pool", "state"}, nil)
	poolMaxRunnersDesc = prometheus.NewDesc("arvm_pool_max_runners",
		"Maximum runners in the pool.", []string{"pool"}, nil)
	poolEnabledDesc = prometheus.NewDesc("arvm_pool_enabled",
		"Whether the pool creates runners (1) or is disabled (0).", []string{"pool"}, nil)
	pausedDesc = prometheus.NewDesc("arvm_paused",
		"Whether arvm is paused (1) or not (0). No pool gets runners meanwhile.", nil, nil)
	queueSizeDesc = prometheus.NewDesc("arvm_queue_size",
		"Jobs for arvm that wait for a runner.", nil, nil)
	activeJobsDesc = prometheus.NewDesc("arvm_active_jobs",
		"Jobs that are running.", nil, nil)
	lastResponseDesc = prometheus.NewDesc("arvm_github_last_response_timestamp_seconds",
		"When GitHub last answered for the scale set for which that is the longest ago, or 0 before it answered for all.", nil, nil)
)

// stateCollector reads the current state when Prometheus asks for it, so that
// it is never out of date.
type stateCollector struct {
	store      *store.Store
	poolMgr    *pool.Manager
	dispatcher *dispatcher.Dispatcher
	// lastResponse returns false if there are no GitHub pools
	lastResponse func() (last time.Time, ok bool)
}

func (c *stateCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, desc := range []*prometheus.Desc{runnersDesc, poolMaxRunnersDesc, poolEnabledDesc, pausedDesc, queueSizeDesc, activeJobsDesc, lastResponseDesc} {
		ch <- desc
	}
}

func (c *stateCollector) Collect(ch chan<- prometheus.Metric) {
	gauge := func(desc *prometheus.Desc, value int, labels ...string) {
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, float64(value), labels...)
	}
	sum, err := dashboard.Overview(c.dispatcher, c.poolMgr, c.store)
	paused := 0
	if sum.Paused {
		paused = 1
	}
	gauge(pausedDesc, paused)
	gauge(queueSizeDesc, sum.QueueSize)
	gauge(activeJobsDesc, sum.ActiveJobs)
	if last, ok := c.lastResponse(); ok {
		seconds := 0.0
		if !last.IsZero() {
			seconds = float64(last.UnixMilli()) / 1000
		}
		ch <- prometheus.MustNewConstMetric(lastResponseDesc, prometheus.GaugeValue, seconds)
	}

	for _, p := range sum.Pools {
		enabled := 0
		if p.Enabled {
			enabled = 1
		}
		gauge(poolEnabledDesc, enabled, p.Name)
		gauge(poolMaxRunnersDesc, p.MaxRunners, p.Name)
	}

	if err != nil {
		ch <- prometheus.NewInvalidMetric(runnersDesc, err)
		return
	}
	// This includes runners of pools that were removed from the configuration
	for key, count := range sum.Runners {
		gauge(runnersDesc, count, key.PoolID, key.State)
	}
}

// metricsErrorLog logs errors while metrics are collected.
type metricsErrorLog struct{ log *logging.Logger }

func (l metricsErrorLog) Println(v ...interface{}) {
	l.log.Error().Msg(strings.TrimSpace(fmt.Sprintln(v...)))
}

// unmatchedPath stands for all requests without a route. Their paths can be
// anything.
const unmatchedPath = "unmatched"

// recordRequests logs and counts all requests, including those that the router
// answers itself because there is no route for them.
func (s *Server) recordRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := s.pathTemplate(r)
		start := time.Now()
		wrapped := &responseWriter{ResponseWriter: w}
		next.ServeHTTP(wrapped, r)
		duration := time.Since(start)

		s.metrics.APIRequest(r.Method, path, wrapped.status())
		// Following logs takes as long as the client wants
		if !followPaths[path] || !followsLogs(r) {
			s.metrics.APIRequestDuration(r.Method, path, duration)
		}
		s.log.Debug().
			Str("method", r.Method).
			Str("path", r.URL.Path).
			Int("status", wrapped.status()).
			Dur("duration", duration).
			Msg("HTTP request")
	})
}

// pathTemplate returns the path of a request's route, with placeholders.
func (s *Server) pathTemplate(r *http.Request) string {
	var match mux.RouteMatch
	if s.router.Match(r, &match) && match.Route != nil {
		if path, err := match.Route.GetPathTemplate(); err == nil {
			return path
		}
	}
	return unmatchedPath
}

// responseWriter remembers the status of a response.
type responseWriter struct {
	http.ResponseWriter
	statusCode int // 0 until it is sent
}

func (rw *responseWriter) status() int {
	if rw.statusCode == 0 {
		return http.StatusOK
	}
	return rw.statusCode
}

func (rw *responseWriter) WriteHeader(code int) {
	if rw.statusCode == 0 {
		rw.statusCode = code
	}
	rw.ResponseWriter.WriteHeader(code)
}

func (rw *responseWriter) Write(data []byte) (int, error) {
	if rw.statusCode == 0 {
		rw.statusCode = http.StatusOK
	}
	return rw.ResponseWriter.Write(data)
}

// Unwrap gives http.ResponseController access to the connection.
func (rw *responseWriter) Unwrap() http.ResponseWriter {
	return rw.ResponseWriter
}
