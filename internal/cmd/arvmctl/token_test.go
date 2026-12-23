package arvmctl

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func runTokenListWith(t *testing.T, handler http.HandlerFunc) (string, error) {
	t.Helper()
	server := httptest.NewServer(handler)
	defer server.Close()

	oldURL, oldToken := serverURL, apiToken
	serverURL, apiToken = server.URL, "arvm_admin"
	defer func() { serverURL, apiToken = oldURL, oldToken }()

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(&out)
	err := runTokenList(cmd, nil)
	return out.String(), err
}

func TestTokenList(t *testing.T) {
	out, err := runTokenListWith(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/tokens" || r.Header.Get("Authorization") != "Bearer arvm_admin" {
			t.Errorf("Unexpected request %s %s", r.Method, r.URL.Path)
		}
		// Fields that a server must never send are not printed either.
		io.WriteString(w, `[{"id":"t1","name":"ci","scopes":["read"],"created_at":"2026-01-01T00:00:00Z","expires_at":"2026-02-01T00:00:00Z","revoked":true,"token":"arvm_secret","token_hash":"abc123"},{"id":"t2","scopes":["admin"],"created_at":"2026-01-02T00:00:00Z","revoked":false}]`)
	})
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if strings.Contains(out, "arvm_secret") || strings.Contains(out, "abc123") || strings.Contains(out, "token") {
		t.Errorf("Expected neither the token nor its hash, got %s", out)
	}

	var got []map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("Expected JSON, got %q: %v", out, err)
	}
	want := `[{"created_at":"2026-01-01T00:00:00Z","expires_at":"2026-02-01T00:00:00Z","id":"t1","name":"ci","revoked":true,"scopes":["read"]},{"created_at":"2026-01-02T00:00:00Z","id":"t2","revoked":false,"scopes":["admin"]}]`
	if data, _ := json.Marshal(got); string(data) != want {
		t.Errorf("Expected %s, got %s", want, data)
	}
}

func TestTokenList_Empty(t *testing.T) {
	out, err := runTokenListWith(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "[]")
	})
	if err != nil || out != "[]\n" {
		t.Errorf("Expected [], got %q, %v", out, err)
	}
}

func TestTokenList_Error(t *testing.T) {
	_, err := runTokenListWith(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `{"error":"Token needs the admin scope"}`)
	})
	if err == nil || !strings.Contains(err.Error(), "failed to list tokens") || !strings.Contains(err.Error(), "needs the admin scope") {
		t.Errorf("Expected the server's reason, got %v", err)
	}
}
