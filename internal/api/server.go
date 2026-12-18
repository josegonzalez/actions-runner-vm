// Package api provides the HTTP API server.
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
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
	}

	srv.setupRoutes()
	return srv
}

func (s *Server) setupRoutes() {
	s.router = mux.NewRouter()

	// Middleware
	s.router.Use(s.loggingMiddleware)
	s.router.Use(s.authMiddleware)

	// API routes
	api := s.router.PathPrefix("/api/v1").Subrouter()

	// Health check (no auth required)
	s.router.HandleFunc("/health", s.handleHealth).Methods(http.MethodGet)
	s.router.HandleFunc("/api/v1/health", s.handleHealth).Methods(http.MethodGet)

	// Runners
	api.HandleFunc("/runners", s.handleListRunners).Methods(http.MethodGet)
	api.HandleFunc("/runners/{id}", s.handleGetRunner).Methods(http.MethodGet)
	api.HandleFunc("/runners/{id}", s.handleDeleteRunner).Methods(http.MethodDelete)
	api.HandleFunc("/runners/{id}/logs", s.handleGetRunnerLogs).Methods(http.MethodGet)

	// Pools
	api.HandleFunc("/pools", s.handleListPools).Methods(http.MethodGet)
	api.HandleFunc("/pools/{name}/status", s.handleGetPoolStatus).Methods(http.MethodGet)
	api.HandleFunc("/pools/{name}/enable", s.handleEnablePool).Methods(http.MethodPost)
	api.HandleFunc("/pools/{name}/disable", s.handleDisablePool).Methods(http.MethodPost)

	// Jobs
	api.HandleFunc("/jobs", s.handleListJobs).Methods(http.MethodGet)

	// Metrics
	api.HandleFunc("/metrics", s.handleMetrics).Methods(http.MethodGet)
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

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Skip auth for health check
		if r.URL.Path == "/health" || r.URL.Path == "/api/v1/health" {
			next.ServeHTTP(w, r)
			return
		}

		// Check auth mode
		switch s.cfg.Auth.Mode {
		case "none":
			next.ServeHTTP(w, r)
			return
		case "optional":
			// Allow request but validate token if present
			if token := extractToken(r); token != "" {
				if !s.validateToken(token) {
					http.Error(w, "Invalid token", http.StatusUnauthorized)
					return
				}
			}
			next.ServeHTTP(w, r)
			return
		case "required":
			token := extractToken(r)
			if token == "" {
				http.Error(w, "Authentication required", http.StatusUnauthorized)
				return
			}
			if !s.validateToken(token) {
				http.Error(w, "Invalid token", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func extractToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimPrefix(auth, "Bearer ")
	}
	return ""
}

func (s *Server) validateToken(token string) bool {
	// TODO: Implement proper token validation against store
	// For now, accept any non-empty token
	return len(token) > 0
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

// ValidateTokenSecure compares tokens in constant time.
func ValidateTokenSecure(provided, expected string) bool {
	return subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) == 1
}
