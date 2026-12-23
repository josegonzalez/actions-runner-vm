package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

func TestCreateToken(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()
	_, admin := createToken(t, s, store.ScopeAdmin)

	w := send(srv, http.MethodPost, "/api/v1/tokens", admin, `{"name":"ci","scopes":["write"]}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("Expected 201, got %d: %s", w.Code, w.Body)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Expected the response not to be cached, got %q", got)
	}

	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	secret, _ := body["token"].(string)
	token, err := s.FindToken(secret)
	if err != nil || token == nil {
		t.Fatalf("Expected the returned token to exist, got %v, %v", token, err)
	}
	want := map[string]any{"id": token.ID, "name": "ci", "scopes": []any{"write"}, "token": secret}
	if !reflect.DeepEqual(body, want) {
		t.Errorf("Expected the ID, name, scopes and token, got %v", body)
	}
}

func TestCreateToken_Invalid(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()
	_, admin := createToken(t, s, store.ScopeAdmin)

	tests := []struct {
		name   string
		body   string
		status int
	}{
		{"empty body", "", http.StatusBadRequest},
		{"not JSON", "name=ci", http.StatusBadRequest},
		{"no scopes", `{"name":"ci"}`, http.StatusBadRequest},
		{"empty scopes", `{"name":"ci","scopes":[]}`, http.StatusBadRequest},
		{"unknown scope", `{"name":"ci","scopes":["read","root"]}`, http.StatusBadRequest},
		{"unknown field", `{"name":"ci","scopes":["read"],"expires_at":"2026-01-01"}`, http.StatusBadRequest},
		{"too large", `{"name":"` + strings.Repeat("a", maxTokenRequestBytes) + `","scopes":["read"]}`, http.StatusRequestEntityTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkError(t, send(srv, http.MethodPost, "/api/v1/tokens", admin, tt.body), tt.status)
		})
	}

	var count int
	if err := s.DB().QueryRow("SELECT COUNT(*) FROM api_tokens").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Errorf("Expected only the admin token, got %d tokens", count)
	}
}

func TestRevokeToken(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()
	srv.cfg.Auth.Mode = "required"
	_, admin := createToken(t, s, store.ScopeAdmin)
	token, secret := createToken(t, s, store.ScopeRead)

	checkError(t, send(srv, http.MethodDelete, "/api/v1/tokens/unknown", admin, ""), http.StatusNotFound)
	if w := send(srv, http.MethodGet, "/api/v1/runners", secret, ""); w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}
	if w := send(srv, http.MethodDelete, "/api/v1/tokens/"+token.ID, admin, ""); w.Code != http.StatusNoContent {
		t.Errorf("Expected 204, got %d", w.Code)
	}
	checkError(t, send(srv, http.MethodGet, "/api/v1/runners", secret, ""), http.StatusUnauthorized)
}

func TestListTokens(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()
	adminToken, admin := createToken(t, s, store.ScopeAdmin)
	revoked, revokedSecret, err := s.CreateToken("", []string{store.ScopeRead, store.ScopeWrite})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RevokeToken(revoked.ID); err != nil {
		t.Fatal(err)
	}
	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	if _, err := s.DB().Exec("UPDATE api_tokens SET expires_at = ? WHERE id = ?", expires, revoked.ID); err != nil {
		t.Fatal(err)
	}

	w := send(srv, http.MethodGet, "/api/v1/tokens", admin, "")
	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d: %s", w.Code, w.Body)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Expected the response not to be cached, got %q", got)
	}
	for _, secret := range []string{admin, revokedSecret} {
		sum := sha256.Sum256([]byte(secret))
		if body := w.Body.String(); strings.Contains(body, strings.TrimPrefix(secret, "arvm_")) || strings.Contains(body, hex.EncodeToString(sum[:])) {
			t.Errorf("Expected neither the token nor its hash, got %s", body)
		}
	}

	var body []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body) != 2 {
		t.Fatalf("Expected 2 tokens, got %v", body)
	}
	tokens, err := s.ListTokens()
	if err != nil {
		t.Fatal(err)
	}
	format := func(t time.Time) string { return t.Format(time.RFC3339Nano) }
	// The admin token was used by this request.
	want := []map[string]any{
		{"id": adminToken.ID, "name": "test", "scopes": []any{"admin"}, "created_at": format(tokens[0].CreatedAt), "last_used_at": format(tokens[0].LastUsedAt.Time), "revoked": false},
		{"id": revoked.ID, "scopes": []any{"read", "write"}, "created_at": format(tokens[1].CreatedAt), "expires_at": format(expires), "revoked": true},
	}
	if !reflect.DeepEqual(body, want) {
		t.Errorf("Expected %v, got %v", want, body)
	}
}

func TestNewTokenInfos_Empty(t *testing.T) {
	data, err := json.Marshal(NewTokenInfos(nil))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "[]" {
		t.Errorf("Expected [], got %s", data)
	}
}

func TestListTokens_DatabaseError(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()
	_, admin := createToken(t, s, store.ScopeAdmin)

	// Reading the other token fails, but finding the admin token does not.
	other, _ := createToken(t, s, store.ScopeRead)
	if _, err := s.DB().Exec("UPDATE api_tokens SET revoked = 'maybe' WHERE id = ?", other.ID); err != nil {
		t.Fatal(err)
	}
	checkError(t, send(srv, http.MethodGet, "/api/v1/tokens", admin, ""), http.StatusInternalServerError)
}
