package api

import (
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"github.com/gorilla/mux"
	"github.com/josegonzalez/actions-runner-vm/internal/dashboard"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// scopePublic marks a route that never needs a token. The other scopes are in
// the store package.
const scopePublic = dashboard.ScopePublic

// handle adds a route and declares the scope that it needs. Requests to routes
// that were added in another way are rejected by authMiddleware.
func (s *Server) handle(method, path, scope string, handler http.HandlerFunc) {
	route := s.router.HandleFunc(path, handler).Methods(method)
	s.scopes[route] = scope
}

// handleDashboard adds a dashboard route and declares the scope that it needs.
// The dashboard checks its requests itself.
func (s *Server) handleDashboard(method, path, scope string, handler http.HandlerFunc) {
	route := s.router.HandleFunc(path, handler).Methods(method)
	s.scopes[route] = scope
	s.dashboardRoutes[route] = false
}

// handleDashboardPrefix adds a dashboard route for every path that starts with
// prefix. Its requests are served without reading the session.
func (s *Server) handleDashboardPrefix(method, prefix, scope string, handler http.HandlerFunc) {
	route := s.router.PathPrefix(prefix).HandlerFunc(handler).Methods(method)
	s.scopes[route] = scope
	s.dashboardRoutes[route] = true
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scope, ok := s.scopes[mux.CurrentRoute(r)]
		if !ok {
			s.log.Error().Str("path", r.URL.Path).Msg("Route does not declare a scope")
			s.writeError(w, http.StatusInternalServerError, "Route does not declare a scope")
			return
		}
		if assets, ok := s.dashboardRoutes[mux.CurrentRoute(r)]; ok {
			s.dashboard.Authorize(w, r, scope, assets, next)
			return
		}
		if scope == scopePublic {
			next.ServeHTTP(w, r)
			return
		}

		// Managing tokens needs a token in every mode. Otherwise anyone could
		// create one.
		mode := s.cfg.Auth.Mode
		managesTokens := scope == store.ScopeAdmin
		if mode == "none" && !managesTokens {
			s.serveWithoutToken(w, r, next)
			return
		}

		secret := extractToken(r)
		if secret == "" {
			if mode == "optional" && !managesTokens {
				s.serveWithoutToken(w, r, next)
				return
			}
			s.writeUnauthorized(w, "Authentication required")
			return
		}

		token, err := s.store.FindToken(secret)
		if err != nil {
			s.log.Error().Err(err).Msg("Failed to check API token")
			s.writeError(w, http.StatusInternalServerError, "Failed to check token")
			return
		}
		if token == nil {
			s.writeUnauthorized(w, "Invalid token")
			return
		}
		if err := s.store.RecordTokenUse(token); err != nil {
			s.log.Warn().Err(err).Str("token_id", token.ID).Msg("Failed to save the last use of an API token")
		}
		if !token.Allows(scope) {
			s.writeError(w, http.StatusForbidden, "Token needs the "+scope+" scope")
			return
		}

		next.ServeHTTP(w, r)
	})
}

// serveWithoutToken passes a request that needs no token to next, unless a
// website may have made the browser send it.
func (s *Server) serveWithoutToken(w http.ResponseWriter, r *http.Request, next http.Handler) {
	message := s.checkHost(r)
	if message == "" && new(http.CrossOriginProtection).Check(r) != nil {
		message = "Requests from other websites need a token"
		if s.cfg.Auth.Mode == "none" {
			message = "Requests from other websites are not allowed"
		}
	}
	if message != "" {
		s.writeError(w, http.StatusForbidden, message)
		return
	}
	next.ServeHTTP(w, r)
}

// checkHost returns why a request without a token is rejected if it uses a
// name for the server that is not known to be its own, since any website's name
// can resolve to its address. Otherwise it returns "". Over HTTPS, the browser
// checks the name with the certificate.
func (s *Server) checkHost(r *http.Request) string {
	if s.cfg.TLS.Enabled || s.allowsHost(r.Host) {
		return ""
	}
	if s.cfg.Auth.Mode == "none" {
		return "Requests must use an IP address, localhost or a name in api.allowed_hosts"
	}
	return "Requests without a token must use an IP address, localhost or a name in api.allowed_hosts"
}

// allowsHost reports whether requests without a token can have this Host
// header.
func (s *Server) allowsHost(host string) bool {
	name := strings.ToLower((&url.URL{Host: host}).Hostname())
	if _, err := netip.ParseAddr(name); err == nil {
		return true
	}
	return name == "localhost" || strings.HasSuffix(name, ".localhost") ||
		slices.ContainsFunc(s.cfg.AllowedHosts, func(allowed string) bool { return strings.EqualFold(allowed, name) })
}

func (s *Server) writeUnauthorized(w http.ResponseWriter, message string) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	s.writeError(w, http.StatusUnauthorized, message)
}

func extractToken(r *http.Request) string {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}
