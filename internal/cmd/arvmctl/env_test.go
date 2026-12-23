package arvmctl

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// restoreConnection puts the shared flag values back after a test.
func restoreConnection(t *testing.T) {
	t.Helper()
	oldURL, oldToken := serverURL, apiToken
	t.Cleanup(func() { serverURL, apiToken = oldURL, oldToken })
}

func TestApplyEnvironment(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		envServer string
		envToken  string
		wantURL   string
		wantToken string
	}{
		{name: "defaults", wantURL: defaultServerURL},
		{name: "environment", envServer: "http://env:1", envToken: "env-token", wantURL: "http://env:1", wantToken: "env-token"},
		{name: "flags", args: []string{"--server", "http://flag:1", "--token", "flag-token"}, wantURL: "http://flag:1", wantToken: "flag-token"},
		{name: "short flags", args: []string{"-s", "http://flag:1", "-t", "flag-token"}, wantURL: "http://flag:1", wantToken: "flag-token"},
		{name: "flags win", args: []string{"--server", "http://flag:1", "--token", "flag-token"}, envServer: "http://env:1", envToken: "env-token", wantURL: "http://flag:1", wantToken: "flag-token"},
		{name: "empty flags win", args: []string{"--server=", "--token="}, envServer: "http://env:1", envToken: "env-token"},
		{name: "server flag and token variable", args: []string{"--server", "http://flag:1"}, envServer: "http://env:1", envToken: "env-token", wantURL: "http://flag:1", wantToken: "env-token"},
		{name: "token flag and server variable", args: []string{"--token", "flag-token"}, envServer: "http://env:1", envToken: "env-token", wantURL: "http://env:1", wantToken: "flag-token"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			restoreConnection(t)
			t.Setenv(serverEnv, tt.envServer)
			t.Setenv(tokenEnv, tt.envToken)

			cmd := &cobra.Command{Use: "test"}
			addConnectionFlags(cmd)
			if err := cmd.ParseFlags(tt.args); err != nil {
				t.Fatalf("ParseFlags: %v", err)
			}
			applyEnvironment(cmd)

			if serverURL != tt.wantURL {
				t.Errorf("Expected server %q, got %q", tt.wantURL, serverURL)
			}
			if apiToken != tt.wantToken {
				t.Errorf("Expected token %q, got %q", tt.wantToken, apiToken)
			}
		})
	}
}

func TestSubcommandsReadEnvironment(t *testing.T) {
	var gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()

	restoreConnection(t)
	t.Setenv(serverEnv, server.URL)
	t.Setenv(tokenEnv, "env-token")

	rootCmd.SetArgs([]string{"pool", "list"})
	t.Cleanup(func() { rootCmd.SetArgs(nil) })
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if gotAuth != "Bearer env-token" {
		t.Errorf("Expected the token from %s, got Authorization %q", tokenEnv, gotAuth)
	}
}

func TestHelpDoesNotShowEnvironmentToken(t *testing.T) {
	t.Setenv(tokenEnv, "secret-from-env")
	t.Setenv(serverEnv, "http://env:1")

	usage := rootCmd.PersistentFlags().FlagUsages()
	if strings.Contains(usage, "secret-from-env") || strings.Contains(usage, "http://env:1") {
		t.Errorf("Expected help to leave out environment values, got:\n%s", usage)
	}
	for _, name := range []string{serverEnv, tokenEnv, defaultServerURL} {
		if !strings.Contains(usage, name) {
			t.Errorf("Expected help to mention %s, got:\n%s", name, usage)
		}
	}
}
