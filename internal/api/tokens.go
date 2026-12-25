package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/gorilla/mux"
	"github.com/josegonzalez/actions-runner-vm/internal/duration"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// maxTokenRequestBytes limits the body of a request to create a token.
const maxTokenRequestBytes = 16 << 10

// createTokenRequest has the settings of a new token. ExpiresIn is a duration,
// or empty for a token that does not expire.
type createTokenRequest struct {
	Name      string   `json:"name"`
	Scopes    []string `json:"scopes"`
	ExpiresIn string   `json:"expires_in"`
}

// tokenResponse is the JSON form of a new token. Keep it in sync with Token in
// pkg/client.
type tokenResponse struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Scopes    []string  `json:"scopes"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	// Unknown fields are rejected so that a misspelled or unsupported setting is
	// not ignored, which could create a token that never expires.
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxTokenRequestBytes))
	decoder.DisallowUnknownFields()

	var req createTokenRequest
	if err := decoder.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			s.writeError(w, http.StatusRequestEntityTooLarge, "Request body is too large")
			return
		}
		s.writeError(w, http.StatusBadRequest, "Invalid request body: "+err.Error())
		return
	}

	lifetime, err := duration.ParseLifetime(req.ExpiresIn)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid expires_in: "+err.Error())
		return
	}

	token, secret, err := s.store.CreateToken(req.Name, req.Scopes, lifetime)
	if errors.Is(err, store.ErrInvalidScopes) {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, http.StatusCreated, tokenResponse{
		ID:        token.ID,
		Name:      token.Name,
		Scopes:    token.Scopes,
		Token:     secret,
		ExpiresAt: token.ExpiresAt.Time,
	})
}

func (s *Server) handleRevokeToken(w http.ResponseWriter, r *http.Request) {
	found, err := s.store.RevokeToken(mux.Vars(r)["id"])
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !found {
		s.writeError(w, http.StatusNotFound, "Token not found")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListTokens(w http.ResponseWriter, r *http.Request) {
	tokens, err := s.store.ListTokens()
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, http.StatusOK, NewTokenInfos(tokens))
}
