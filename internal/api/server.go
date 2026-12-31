// Package api provides the HTTP API server.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/gorilla/mux"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dashboard"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/duration"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/usage"
)

// Server is the HTTP API server.
type Server struct {
	cfg        config.APIConfig
	store      *store.Store
	runnerMgr  *runner.Manager
	poolMgr    *pool.Manager
	dispatcher *dispatcher.Dispatcher
	metrics    *metrics.Metrics
	usage      *usage.Reporter
	log        *logging.Logger
	server     *http.Server
	router     *mux.Router
	handler    http.Handler
	// scopes has the scope that each route needs
	scopes map[*mux.Route]string
	// dashboardRoutes has the dashboard's routes, which use its own
	// authentication. The value is true for assets.
	dashboardRoutes map[*mux.Route]bool
	// dashboard is nil unless api.dashboard.enabled is set
	dashboard *dashboard.Dashboard
	// closing ends when the server shuts down
	closing context.Context
	// deleteWait is how long a request waits until a runner is deleted. It must
	// be shorter than the server's write timeout and the timeout of clients.
	deleteWait time.Duration
	// lastResponse is set by WatchGitHub
	lastResponse func() (last time.Time, ok bool)
	// lastGiteaResponse is set by WatchGitea, and nil if there is nothing to wait for
	lastGiteaResponse func() time.Time
	maxGiteaAge       time.Duration
	now               func() time.Time
	// runURL is set by LinkRuns
	runURL func(*store.Job) string
}

// maxResponseAge is how long ago GitHub's last answer can be while arvm is ready.
// GitHub answers each request for jobs after about a minute. Gitea answers at once,
// but is only asked after each gitea.poll_interval.
const maxResponseAge = 3 * time.Minute

// NewServer creates a new API server. It serves m and adds the state of runners,
// pools and jobs to it, so m can only be used for one server.
func NewServer(
	cfg config.APIConfig,
	s *store.Store,
	runnerMgr *runner.Manager,
	poolMgr *pool.Manager,
	d *dispatcher.Dispatcher,
	m *metrics.Metrics,
	log *logging.Logger,
) *Server {
	srv := &Server{
		cfg:        cfg,
		store:      s,
		runnerMgr:  runnerMgr,
		poolMgr:    poolMgr,
		dispatcher: d,
		metrics:    m,
		usage:      usage.NewReporter(s, poolMgr),
		log:        log,
		scopes:     make(map[*mux.Route]string),
		deleteWait: 20 * time.Second,
		now:        time.Now,
		runURL:     func(*store.Job) string { return "" },

		dashboardRoutes: make(map[*mux.Route]bool),
	}

	// The dashboard's routes need closing when they are added
	closing, stop := context.WithCancel(context.Background())
	srv.closing = closing

	m.Registry().MustRegister(&stateCollector{store: s, poolMgr: poolMgr, dispatcher: d, lastResponse: srv.lastGitHubResponse})
	srv.setupRoutes()

	srv.server = &http.Server{
		Addr:         cfg.Listen,
		Handler:      srv.handler,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}
	srv.server.RegisterOnShutdown(stop)

	return srv
}

// WatchGitHub sets where the time of GitHub's last answer comes from. Its ok is
// false if there is nothing to wait for, as without a call of WatchGitHub. It
// must be called before the server is used, and its argument must not block.
func (s *Server) WatchGitHub(lastResponse func() (last time.Time, ok bool)) {
	s.lastResponse = lastResponse
}

// WatchGitea sets where the time of Gitea's last answer comes from, which is zero
// before the first one. interval is the time between two requests. Without a call of
// WatchGitea, Gitea is not checked. It must be called before the server is used, and
// lastResponse must not block for long.
func (s *Server) WatchGitea(lastResponse func() time.Time, interval time.Duration) {
	s.lastGiteaResponse = lastResponse
	s.maxGiteaAge = maxResponseAge + interval
}

// LinkRuns sets where the address of a job's run comes from, which is empty if
// there is none. Without a call of LinkRuns, no job has one. It must be called
// before the server is used.
func (s *Server) LinkRuns(runURL func(*store.Job) string) {
	s.runURL = runURL
}

func (s *Server) lastGitHubResponse() (last time.Time, ok bool) {
	if s.lastResponse == nil {
		return time.Time{}, false
	}
	return s.lastResponse()
}

// disconnected returns the names of the providers that arvm cannot get jobs from. It
// sends no requests.
func (s *Server) disconnected() []string {
	var names []string
	check := func(name string, last time.Time, maxAge time.Duration) {
		if last.IsZero() || s.now().Sub(last) > maxAge {
			names = append(names, name)
		}
	}
	if last, ok := s.lastGitHubResponse(); ok {
		check("GitHub", last, maxResponseAge)
	}
	if s.lastGiteaResponse != nil {
		check("Gitea", s.lastGiteaResponse(), s.maxGiteaAge)
	}
	return names
}

func (s *Server) setupRoutes() {
	s.router = mux.NewRouter()
	s.handler = s.recordRequests(s.router)

	// Middleware
	s.router.Use(s.authMiddleware)

	// Health check
	s.handle(http.MethodGet, "/health", scopePublic, s.handleHealth)
	s.handle(http.MethodGet, "/api/v1/health", scopePublic, s.handleHealth)

	// Connection to GitHub and Gitea
	s.handle(http.MethodGet, "/ready", scopePublic, s.handleReady)
	s.handle(http.MethodGet, "/api/v1/ready", scopePublic, s.handleReady)

	// Runners
	s.handle(http.MethodGet, "/api/v1/runners", store.ScopeRead, s.handleListRunners)
	s.handle(http.MethodGet, "/api/v1/runners/{id}", store.ScopeRead, s.handleGetRunner)
	s.handle(http.MethodDelete, "/api/v1/runners/{id}", store.ScopeWrite, s.handleDeleteRunner)
	s.handle(http.MethodGet, logsPath, store.ScopeRead, s.handleGetRunnerLogs)

	// Pools
	s.handle(http.MethodGet, "/api/v1/pools", store.ScopeRead, s.handleListPools)
	s.handle(http.MethodGet, "/api/v1/pools/{name}/status", store.ScopeRead, s.handleGetPoolStatus)
	s.handle(http.MethodPost, "/api/v1/pools/{name}/enable", store.ScopeWrite, s.handleEnablePool)
	s.handle(http.MethodPost, "/api/v1/pools/{name}/disable", store.ScopeWrite, s.handleDisablePool)

	// Pause
	s.handle(http.MethodGet, "/api/v1/pause", store.ScopeRead, s.handleGetPause)
	s.handle(http.MethodPost, "/api/v1/pause", store.ScopeWrite, s.handleChange(s.poolMgr.Pause))
	s.handle(http.MethodPost, "/api/v1/resume", store.ScopeWrite, s.handleChange(s.poolMgr.Resume))

	// Jobs
	s.handle(http.MethodGet, "/api/v1/jobs", store.ScopeRead, s.handleListJobs)
	s.handle(http.MethodGet, "/api/v1/usage", store.ScopeRead, s.handleGetUsage)

	// Metrics
	s.handle(http.MethodGet, "/api/v1/metrics", store.ScopeRead, s.metrics.Handler(metricsErrorLog{s.log}).ServeHTTP)

	// Tokens
	s.handle(http.MethodGet, "/api/v1/tokens", store.ScopeAdmin, s.handleListTokens)
	s.handle(http.MethodPost, "/api/v1/tokens", store.ScopeAdmin, s.handleCreateToken)
	s.handle(http.MethodDelete, "/api/v1/tokens/{id}", store.ScopeAdmin, s.handleRevokeToken)

	if s.cfg.Dashboard.Enabled {
		s.setupDashboard()
	}
}

// setupDashboard adds the dashboard's routes. Its templates are embedded, so
// it can only fail to start because of a mistake in them.
func (s *Server) setupDashboard() {
	d, err := dashboard.New(dashboard.Deps{
		PoolMgr:      s.poolMgr,
		Store:        s.store,
		Dispatcher:   s.dispatcher,
		Closing:      s.closing,
		RunnerMgr:    func() *runner.Manager { return s.runnerMgr },
		DeleteWait:   func() time.Duration { return s.deleteWait },
		Mode:         func() string { return s.cfg.Auth.Mode },
		TLS:          func() bool { return s.cfg.TLS.Enabled },
		CheckHost:    s.checkHost,
		Disconnected: s.disconnected,
		Usage:        s.usage,
		RunURL:       func(j *store.Job) string { return s.runURL(j) },
		Log:          s.log,
	})
	if err != nil {
		panic(err)
	}
	s.dashboard = d
	for _, route := range d.Routes() {
		if route.Prefix {
			s.handleDashboardPrefix(route.Method, route.Path, route.Scope, route.Handler)
		} else {
			s.handleDashboard(route.Method, route.Path, route.Scope, route.Handler)
		}
	}
}

// Handler returns the HTTP handler for testing.
func (s *Server) Handler() http.Handler {
	return s.handler
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	response := map[string]interface{}{
		"status": "ok",
		"time":   time.Now().UTC().Format(time.RFC3339),
	}
	s.writeJSON(w, http.StatusOK, response)
}

// handleReady gives no reason, since it needs no token.
func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if len(s.disconnected()) > 0 {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not ready"})
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) handleListRunners(w http.ResponseWriter, r *http.Request) {
	poolID := r.URL.Query().Get("pool")
	state := r.URL.Query().Get("state")

	runners, err := s.runnerMgr.List(poolID, state)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	response := make([]runnerResponse, 0, len(runners))
	for _, r := range runners {
		response = append(response, newRunnerResponse(r))
	}
	s.writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleGetRunner(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := vars["id"]

	runner := s.runnerMgr.Get(id)
	if runner == nil {
		s.writeError(w, http.StatusNotFound, "Runner not found")
		return
	}

	s.writeJSON(w, http.StatusOK, newRunnerResponse(runner))
}

func (s *Server) handleDeleteRunner(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := vars["id"]

	// The deletion goes on after the wait, or if the client disconnects
	ctx, cancel := context.WithTimeout(r.Context(), s.deleteWait)
	defer cancel()
	err := s.runnerMgr.Delete(ctx, id)
	if errors.Is(err, runner.ErrDeleting) {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListPools(w http.ResponseWriter, r *http.Request) {
	snapshot := s.poolMgr.Snapshot()
	pools := make([]map[string]interface{}, 0, len(snapshot))

	for _, p := range snapshot {
		pools = append(pools, map[string]interface{}{
			"name":        p.Config.Name,
			"backend":     p.Config.Backend,
			"labels":      p.Config.Labels,
			"max_runners": p.Config.MaxRunners,
			"enabled":     p.Enabled,
			"available":   p.Available,
		})
	}

	s.writeJSON(w, http.StatusOK, pools)
}

func (s *Server) handleGetPoolStatus(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	name := vars["name"]

	status, err := s.poolMgr.GetStatus(name)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if status == nil {
		s.writeError(w, http.StatusNotFound, "Pool not found")
		return
	}

	s.writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleEnablePool(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	name := vars["name"]

	s.handleChange(func() error { return s.poolMgr.Enable(name) })(w, r)
}

func (s *Server) handleDisablePool(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	name := vars["name"]

	s.handleChange(func() error { return s.poolMgr.Disable(name) })(w, r)
}

// handleChange answers a request that changes pools with change. The runners of closed
// pools are removed in the background.
func (s *Server) handleChange(change func() error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		err := change()
		if errors.Is(err, pool.ErrNotFound) {
			s.writeError(w, http.StatusNotFound, "Pool not found")
			return
		}
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) handleGetPause(w http.ResponseWriter, r *http.Request) {
	response := map[string]interface{}{"paused": false, "waiting_jobs": s.dispatcher.GetQueueSize()}
	if since, paused := s.poolMgr.Paused(); paused {
		response["paused"] = true
		response["since"] = since.UTC().Format(time.RFC3339)
	}
	s.writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) {
	sinceStr := r.URL.Query().Get("since")
	poolID := r.URL.Query().Get("pool")

	since := 24 * time.Hour
	if sinceStr != "" {
		d, err := duration.Parse(sinceStr)
		if err == nil {
			since = d
		}
	}

	jobs, err := s.store.ListJobs(time.Now().Add(-since), poolID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	response := make([]jobResponse, 0, len(jobs))
	for _, j := range jobs {
		response = append(response, newJobResponse(j, s.runURL(j)))
	}
	s.writeJSON(w, http.StatusOK, response)
}

// handleGetUsage returns how much the jobs of each repository used.
func (s *Server) handleGetUsage(w http.ResponseWriter, r *http.Request) {
	period := usage.DefaultPeriod
	if since := r.URL.Query().Get("since"); since != "" {
		var err error
		if period, err = duration.Parse(since); err != nil {
			s.writeError(w, http.StatusBadRequest, "invalid since: "+err.Error())
			return
		}
	}
	report, err := s.usage.Report(r.Context(), period, r.URL.Query().Get("pool"))
	if errors.Is(err, usage.ErrBusy) {
		s.writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, report)
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data) // Fails if the client is gone
}

func (s *Server) writeError(w http.ResponseWriter, status int, message string) {
	s.writeJSON(w, status, map[string]string{"error": message})
}
