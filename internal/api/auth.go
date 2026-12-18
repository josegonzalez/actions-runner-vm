package api

import (
	"net/http"
	"strings"

	"github.com/gorilla/mux"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// scopePublic marks a route that never needs a token. The other scopes are in
// the store package.
const scopePublic = "public"

// handle adds a route and declares the scope that it needs. Requests to routes
// that were added in another way are rejected by authMiddleware.
func (s *Server) handle(method, path, scope string, handler http.HandlerFunc) {
	route := s.router.HandleFunc(path, handler).Methods(method)
	s.scopes[route] = scope
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scope, ok := s.scopes[mux.CurrentRoute(r)]
		if !ok {
			s.log.Error().Str("path", r.URL.Path).Msg("Route does not declare a scope")
			s.writeError(w, http.StatusInternalServerError, "Route does not declare a scope")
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
			next.ServeHTTP(w, r)
			return
		}

		secret := extractToken(r)
		if secret == "" {
			if mode == "optional" && !managesTokens {
				next.ServeHTTP(w, r)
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
