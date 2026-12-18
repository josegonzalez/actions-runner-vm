// Package api provides the HTTP API server.
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/gorilla/mux"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// Server is the HTTP API server.
type Server struct {
	cfg        config.APIConfig
	store      *store.Store
	runnerMgr  *runner.Manager
	poolMgr    *pool.Manager
	dispatcher *dispatcher.Dispatcher
	log        *logging.Logger
	server     *http.Server
	router     *mux.Router
	// scopes has the scope that each route needs
	scopes map[*mux.Route]string
}

// NewServer creates a new API server.
func NewServer(
	cfg config.APIConfig,
	s *store.Store,
	runnerMgr *runner.Manager,
	poolMgr *pool.Manager,
	d *dispatcher.Dispatcher,
	log *logging.Logger,
) *Server {
	srv := &Server{
		cfg:        cfg,
		store:      s,
		runnerMgr:  runnerMgr,
		poolMgr:    poolMgr,
		dispatcher: d,
		log:        log,
		scopes:     make(map[*mux.Route]string),
	}

	srv.setupRoutes()
	return srv
}

func (s *Server) setupRoutes() {
	s.router = mux.NewRouter()

	// Middleware
	s.router.Use(s.loggingMiddleware)
	s.router.Use(s.authMiddleware)

	// Health check
	s.handle(http.MethodGet, "/health", scopePublic, s.handleHealth)
	s.handle(http.MethodGet, "/api/v1/health", scopePublic, s.handleHealth)

	// Runners
	s.handle(http.MethodGet, "/api/v1/runners", store.ScopeRead, s.handleListRunners)
	s.handle(http.MethodGet, "/api/v1/runners/{id}", store.ScopeRead, s.handleGetRunner)
	s.handle(http.MethodDelete, "/api/v1/runners/{id}", store.ScopeWrite, s.handleDeleteRunner)
	s.handle(http.MethodGet, "/api/v1/runners/{id}/logs", store.ScopeRead, s.handleGetRunnerLogs)

	// Pools
	s.handle(http.MethodGet, "/api/v1/pools", store.ScopeRead, s.handleListPools)
	s.handle(http.MethodGet, "/api/v1/pools/{name}/status", store.ScopeRead, s.handleGetPoolStatus)
	s.handle(http.MethodPost, "/api/v1/pools/{name}/enable", store.ScopeWrite, s.handleEnablePool)
	s.handle(http.MethodPost, "/api/v1/pools/{name}/disable", store.ScopeWrite, s.handleDisablePool)

	// Jobs
	s.handle(http.MethodGet, "/api/v1/jobs", store.ScopeRead, s.handleListJobs)

	// Metrics
	s.handle(http.MethodGet, "/api/v1/metrics", store.ScopeRead, s.handleMetrics)

	// Tokens
	s.handle(http.MethodPost, "/api/v1/tokens", store.ScopeAdmin, s.handleCreateToken)
	s.handle(http.MethodDelete, "/api/v1/tokens/{id}", store.ScopeAdmin, s.handleRevokeToken)
}

func (s *Server) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		wrapped := &responseWriter{ResponseWriter: w, statusCode: http.StatusOK}
		next.ServeHTTP(wrapped, r)
		s.log.Debug().
			Str("method", r.Method).
			Str("path", r.URL.Path).
			Int("status", wrapped.statusCode).
			Dur("duration", time.Since(start)).
			Msg("HTTP request")
	})
}

type responseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.statusCode = code
	rw.ResponseWriter.WriteHeader(code)
}

// ListenAndServe starts the HTTP server.
func (s *Server) ListenAndServe() error {
	s.server = &http.Server{
		Addr:         s.cfg.Listen,
		Handler:      s.router,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	s.log.Info().Str("addr", s.cfg.Listen).Msg("Starting API server")

	if s.cfg.TLS.Enabled {
		return s.server.ListenAndServeTLS(s.cfg.TLS.CertFile, s.cfg.TLS.KeyFile)
	}
	return s.server.ListenAndServe()
}

// Shutdown gracefully shuts down the server.
func (s *Server) Shutdown(ctx context.Context) error {
	if s.server == nil {
		return nil
	}
	return s.server.Shutdown(ctx)
}

// Handler returns the HTTP handler for testing.
func (s *Server) Handler() http.Handler {
	return s.router
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	response := map[string]interface{}{
		"status": "ok",
		"time":   time.Now().UTC().Format(time.RFC3339),
	}
	s.writeJSON(w, http.StatusOK, response)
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

	if err := s.runnerMgr.Delete(r.Context(), id); err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleGetRunnerLogs(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := vars["id"]

	logs, err := s.runnerMgr.GetLogs(r.Context(), id)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	w.Header().Set("Content-Type", "text/plain")
	w.Write([]byte(logs))
}

func (s *Server) handleListPools(w http.ResponseWriter, r *http.Request) {
	poolNames := s.poolMgr.List()
	pools := make([]map[string]interface{}, 0, len(poolNames))

	for _, name := range poolNames {
		p := s.poolMgr.Get(name)
		if p != nil {
			pools = append(pools, map[string]interface{}{
				"name":        p.Config.Name,
				"backend":     p.Config.Backend,
				"labels":      p.Config.Labels,
				"max_runners": p.Config.MaxRunners,
				"enabled":     p.Enabled,
			})
		}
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

	if err := s.poolMgr.Enable(name); err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDisablePool(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	name := vars["name"]

	if err := s.poolMgr.Disable(name); err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) {
	sinceStr := r.URL.Query().Get("since")
	poolID := r.URL.Query().Get("pool")

	since := 24 * time.Hour
	if sinceStr != "" {
		d, err := time.ParseDuration(sinceStr)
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
		response = append(response, newJobResponse(j))
	}
	s.writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	// Return basic metrics
	metrics := map[string]interface{}{
		"active_jobs": s.dispatcher.GetActiveJobs(),
		"queue_size":  s.dispatcher.GetQueueSize(),
		"pools":       len(s.poolMgr.List()),
	}

	s.writeJSON(w, http.StatusOK, metrics)
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

func (s *Server) writeError(w http.ResponseWriter, status int, message string) {
	s.writeJSON(w, status, map[string]string{"error": message})
}
