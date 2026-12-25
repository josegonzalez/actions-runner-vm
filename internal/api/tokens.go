package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/gorilla/mux"
	"github.com/josegonzalez/actions-runner-vm/internal/duration"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// maxTokenRequestBytes limits the body of a request to create a token.
const maxTokenRequestBytes = 16 << 10

// lifetime is how long a token is valid, written as a duration. An empty text
// means that it does not expire, for which it is 0.
type lifetime time.Duration

// UnmarshalJSON also gets null, which is refused since it is more likely a
// mistake than a wish for a token that never expires.
func (l *lifetime) UnmarshalJSON(data []byte) error {
	var text *string
	if err := json.Unmarshal(data, &text); err != nil || text == nil {
		return errors.New("expires_in must be a text such as \"7d\"")
	}
	*l = 0
	if *text == "" {
		return nil
	}
	d, err := duration.ParseLifetime(*text)
	if err != nil {
		return fmt.Errorf("expires_in: %w", err)
	}
	*l = lifetime(d)
	return nil
}

type createTokenRequest struct {
	Name      string   `json:"name"`
	Scopes    []string `json:"scopes"`
	ExpiresIn lifetime `json:"expires_in"`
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

	token, secret, err := s.store.CreateToken(req.Name, req.Scopes, time.Duration(req.ExpiresIn))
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
