// Package arvm implements the arvm daemon CLI commands.
package arvm

import (
	"bytes"
	"io"
	"log"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/pkg/version"
)

func TestRootCommand(t *testing.T) {
	// Test that root command is properly configured
	if rootCmd.Use != "arvm" {
		t.Errorf("Expected Use to be 'arvm', got %s", rootCmd.Use)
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

func TestConfigFlag(t *testing.T) {
	// Test that config flag is registered
	flag := rootCmd.PersistentFlags().Lookup("config")
	if flag == nil {
		t.Error("Expected 'config' flag to be registered")
	}

	if flag.Shorthand != "c" {
		t.Errorf("Expected shorthand to be 'c', got %s", flag.Shorthand)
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
