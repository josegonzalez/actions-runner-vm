// Package arvmctl implements the arvmctl CLI commands.
package arvmctl

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/pkg/client"
	"github.com/josegonzalez/actions-runner-vm/pkg/version"
	"github.com/spf13/cobra"
)

func TestRootCommand(t *testing.T) {
	// Test that root command is properly configured
	if rootCmd.Use != "arvmctl" {
		t.Errorf("Expected Use to be 'arvmctl', got %s", rootCmd.Use)
	}

	if rootCmd.Short == "" {
		t.Error("Expected Short description to be set")
	}

	if rootCmd.Long == "" {
		t.Error("Expected Long description to be set")
	}

	if rootCmd.Version != version.Version {
		t.Errorf("Expected Version to be %s, got %s", version.Version, rootCmd.Version)
	}
}

func TestVersionCommand(t *testing.T) {
	// Test that version command is properly configured
	if versionCmd.Use != "version" {
		t.Errorf("Expected Use to be 'version', got %s", versionCmd.Use)
	}

	if versionCmd.Short == "" {
		t.Error("Expected Short description to be set")
	}

	if versionCmd.Run == nil {
		t.Error("Expected Run function to be set")
	}
}

func TestServerFlag(t *testing.T) {
	// Test that server flag is registered
	flag := rootCmd.PersistentFlags().Lookup("server")
	if flag == nil {
		t.Error("Expected 'server' flag to be registered")
	}

	if flag.Shorthand != "s" {
		t.Errorf("Expected shorthand to be 's', got %s", flag.Shorthand)
	}

	if flag.DefValue != "http://localhost:8443" {
		t.Errorf("Expected default value to be 'http://localhost:8443', got %s", flag.DefValue)
	}
}

func TestTokenFlag(t *testing.T) {
	// Test that token flag is registered
	flag := rootCmd.PersistentFlags().Lookup("token")
	if flag == nil {
		t.Error("Expected 'token' flag to be registered")
	}

	if flag.Shorthand != "t" {
		t.Errorf("Expected shorthand to be 't', got %s", flag.Shorthand)
	}
}

func TestRootHasVersionCommand(t *testing.T) {
	// Test that version command is added to root
	found := false
	for _, cmd := range rootCmd.Commands() {
		if cmd.Use == "version" {
			found = true
			break
		}
	}
	if !found {
		t.Error("Expected version command to be added to root")
	}
}

func TestExecute(t *testing.T) {
	// Just test that Execute function exists and returns an error type
	// We can't actually run it without a proper setup
	_ = Execute
}

func TestExplainUnauthorized(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{"none", nil, false},
		{"another", errors.New("connection refused"), false},
		{"forbidden", &client.StatusError{StatusCode: http.StatusForbidden}, false},
		{"unauthorized", fmt.Errorf("failed to list runners: %w", &client.StatusError{StatusCode: http.StatusUnauthorized}), true},
	} {
		root := &cobra.Command{Use: "root"}
		list := &cobra.Command{Use: "list", RunE: func(*cobra.Command, []string) error { return tt.err }}
		group := &cobra.Command{Use: "runner"}
		group.AddCommand(list)
		root.AddCommand(group)
		explainUnauthorized(root)
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs([]string{"runner", "list"})
		if err := root.Execute(); !errors.Is(err, tt.err) {
			t.Errorf("%s: expected %v, got %v", tt.name, tt.err, err)
		}
		if got := strings.Contains(out.String(), "arvm token create --scope admin"); got != tt.want {
			t.Errorf("%s: expected how to create a token: %t, got %s", tt.name, tt.want, out.String())
		}
		if got := strings.Contains(out.String(), "Usage:"); got != (tt.err != nil && !tt.want) {
			t.Errorf("%s: expected the usage only for other errors, got %s", tt.name, out.String())
		}
	}
}

// The token can be revoked while the command waits.
func TestPause_WaitExplainsUnauthorized(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	t.Setenv(serverEnv, server.URL)
	savedURL := serverURL
	var out bytes.Buffer
	rootCmd.SetArgs([]string{"pause", "--wait"})
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&out)
	defer func() {
		serverURL, pauseWait, pauseCmd.SilenceUsage = savedURL, false, false
		rootCmd.SetArgs(nil)
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
	}()
	for range 2 {
		out.Reset()
		if err := Execute(); err == nil {
			t.Error("Expected an error")
		}
		text := out.String()
		if strings.Count(text, "arvm token create --scope admin") != 1 || !strings.Contains(text, "This did not end the pause") || strings.Contains(text, "Usage:") {
			t.Errorf("Expected once how to create a token, and no usage, got %s", text)
		}
	}
}

// Go's HTTP client can log a part of an answer, which can have a secret.
func TestExecute_FiltersStandardLogger(t *testing.T) {
	usual := log.Writer()
	defer log.SetOutput(usual)
	var out bytes.Buffer
	log.SetOutput(&out)
	rootCmd.SetArgs([]string{"help"})
	rootCmd.SetOut(io.Discard)
	defer func() {
		rootCmd.SetArgs(nil)
		rootCmd.SetOut(nil)
	}()
	if err := Execute(); err != nil {
		t.Fatal(err)
	}
	log.Print("Unsolicited response received on idle HTTP channel starting with secret")
	if strings.Contains(out.String(), "secret") || !strings.Contains(out.String(), "Unsolicited") {
		t.Errorf("Expected the message without the data, got %q", out.String())
	}
}
