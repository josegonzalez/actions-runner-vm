package api

import (
	"bufio"
	"context"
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
		{"expires_in 0", `{"name":"ci","scopes":["read"],"expires_in":"0"}`, http.StatusBadRequest},
		{"expires_in 0d", `{"name":"ci","scopes":["read"],"expires_in":"0d"}`, http.StatusBadRequest},
		{"expires_in negative", `{"name":"ci","scopes":["read"],"expires_in":"-1h"}`, http.StatusBadRequest},
		{"expires_in no duration", `{"name":"ci","scopes":["read"],"expires_in":"soon"}`, http.StatusBadRequest},
		{"expires_in without unit", `{"name":"ci","scopes":["read"],"expires_in":"90"}`, http.StatusBadRequest},
		{"expires_in number", `{"name":"ci","scopes":["read"],"expires_in":90}`, http.StatusBadRequest},
		{"expires_in null", `{"name":"ci","scopes":["read"],"expires_in":null}`, http.StatusBadRequest},
		{"expires_in too long", `{"name":"ci","scopes":["read"],"expires_in":"200000d"}`, http.StatusBadRequest},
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

func TestCreateToken_ExpiresIn(t *testing.T) {
	tests := []struct {
		name     string
		field    string
		lifetime time.Duration
	}{
		{"7 days", `,"expires_in":"7d"`, 7 * 24 * time.Hour},
		{"minutes", `,"expires_in":"90m"`, 90 * time.Minute},
		{"missing", "", 0},
		{"empty", `,"expires_in":""`, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, s := setupTestServer(t)
			defer s.Close()
			_, admin := createToken(t, s, store.ScopeAdmin)

			w := send(srv, http.MethodPost, "/api/v1/tokens", admin, `{"name":"ci","scopes":["read"]`+tt.field+`}`)
			if w.Code != http.StatusCreated {
				t.Fatalf("Expected 201, got %d: %s", w.Code, w.Body)
			}
			var created map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
				t.Fatal(err)
			}
			var listed []map[string]any
			if err := json.Unmarshal(send(srv, http.MethodGet, "/api/v1/tokens", admin, "").Body.Bytes(), &listed); err != nil || len(listed) != 2 {
				t.Fatalf("Expected 2 tokens, got %v, %v", listed, err)
			}

			got, ok := created["expires_at"]
			if ok != (tt.lifetime > 0) || got != listed[1]["expires_at"] {
				t.Fatalf("Expected the same end in the answer and the list, got %v and %v", created, listed[1])
			}
			if tt.lifetime == 0 {
				return
			}
			var times [2]time.Time
			for i, field := range []string{"created_at", "expires_at"} {
				var err error
				if times[i], err = time.Parse(time.RFC3339, listed[1][field].(string)); err != nil {
					t.Fatal(err)
				}
			}
			if lifetime := times[1].Sub(times[0]); lifetime != tt.lifetime || !strings.HasSuffix(got.(string), "Z") {
				t.Errorf("Expected an end in UTC after %s, got %v after %s", tt.lifetime, got, lifetime)
			}
		})
	}
}

func setExpiry(t *testing.T, s *store.Store, id string, expires time.Time) {
	t.Helper()
	if _, err := s.DB().Exec("UPDATE api_tokens SET expires_at = ? WHERE id = ?", expires.UTC(), id); err != nil {
		t.Fatal(err)
	}
}

func TestExpiredToken(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()
	srv.cfg.Auth.Mode = "required"
	token, secret := createToken(t, s, store.ScopeAdmin)

	setExpiry(t, s, token.ID, time.Now().Add(time.Minute))
	if w := send(srv, http.MethodGet, "/api/v1/runners", secret, ""); w.Code != http.StatusOK {
		t.Errorf("Expected 200 before the end, got %d", w.Code)
	}
	setExpiry(t, s, token.ID, time.Now().Add(-time.Second))
	checkError(t, send(srv, http.MethodGet, "/api/v1/runners", secret, ""), http.StatusUnauthorized)
	checkError(t, send(srv, http.MethodPost, "/api/v1/tokens", secret, `{"scopes":["admin"]}`), http.StatusUnauthorized)
}

func TestExpiredToken_FollowingLogsGoesOn(t *testing.T) {
	srv, s, b := setupLogsWith(t, withDashboard("required"))
	token, secret := createToken(t, s, store.ScopeRead)
	setExpiry(t, s, token.ID, time.Now().Add(time.Hour))
	b.Append("before\n")

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, serve(t, srv)+"/api/v1/runners/r1/logs?follow=true", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	r := bufio.NewReader(resp.Body)
	if line, err := r.ReadString('\n'); err != nil || line != "[runner] before\n" {
		t.Fatalf("Expected the first line, got %q, %v", line, err)
	}

	setExpiry(t, s, token.ID, time.Now().Add(-time.Second))
	checkError(t, send(srv, http.MethodGet, "/api/v1/runners/r1/logs", secret, ""), http.StatusUnauthorized)
	b.Append("after\n")
	if line, err := r.ReadString('\n'); err != nil || line != "[runner] after\n" {
		t.Errorf("Expected the stream to go on, got %q, %v", line, err)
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
	revoked, revokedSecret, err := s.CreateToken("", []string{store.ScopeRead, store.ScopeWrite}, 0)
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
