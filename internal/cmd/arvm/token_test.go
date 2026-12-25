package arvm

import (
	"bytes"
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// createToken runs the command with a configuration that has no GitHub
// credentials, and returns its output.
func createToken(t *testing.T, dbPath, name string, scopes []string) (string, error) {
	t.Helper()
	setConfigFlag(t, writeFile(t, databaseConfig(dbPath), t.TempDir(), "config.yaml"))
	tokenName, tokenScopes = name, scopes

	var out bytes.Buffer
	tokenCreateCmd.SetOut(&out)
	t.Cleanup(func() {
		tokenName, tokenScopes = "", []string{store.ScopeRead}
		tokenCreateCmd.SetOut(nil)
	})
	err := tokenCreateCmd.RunE(tokenCreateCmd, nil)
	return out.String(), err
}

func checkToken(t *testing.T, s *store.Store, out, name, scope string) {
	t.Helper()
	m := regexp.MustCompile(`^Token ID: (\S+)\nToken: (\S+)\n`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("Expected the token and its ID, got %q", out)
	}
	token, err := s.FindToken(m[2])
	if err != nil || token == nil {
		t.Fatalf("Expected the printed token to exist, got %v, %v", token, err)
	}
	if token.ID != m[1] || token.Name != name || strings.Join(token.Scopes, ",") != scope {
		t.Errorf("Expected ID %s, name %s and scope %s, got %+v", m[1], name, scope, token)
	}
}

func TestTokenCreate_BeforeFirstStart(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	out, err := createToken(t, dbPath, "first", []string{"admin"})
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	s, err := store.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	checkToken(t, s, out, "first", "admin")
}

func TestTokenCreate_WhileServerRuns(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	s, err := store.NewLocked(dbPath, logging.New("fatal"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	out, err := createToken(t, dbPath, "ci", []string{"read"})
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	checkToken(t, s, out, "ci", "read")
}

func TestTokenCreate_Errors(t *testing.T) {
	isolate(t)
	out, err := createToken(t, filepath.Join(t.TempDir(), "state.db"), "ci", []string{"root"})
	if !errors.Is(err, store.ErrInvalidScopes) {
		t.Errorf("Expected ErrInvalidScopes, got %v", err)
	}
	if out != "" {
		t.Errorf("Expected no output, got %q", out)
	}

	if _, err := createToken(t, filepath.Join(t.TempDir(), "missing", "state.db"), "ci", []string{"read"}); err == nil {
		t.Error("Expected an error if the data directory does not exist")
	}

	resetConfigFlag()
	if err := tokenCreateCmd.RunE(tokenCreateCmd, nil); err == nil {
		t.Error("Expected an error without a config file")
	}
}

func TestTokenCreateFlags(t *testing.T) {
	if flag := tokenCreateCmd.Flags().Lookup("name"); flag == nil || flag.Shorthand != "n" {
		t.Errorf("Expected a 'name' flag with shorthand 'n', got %+v", flag)
	}
	if flag := tokenCreateCmd.Flags().Lookup("scope"); flag == nil || flag.DefValue != "[read]" {
		t.Errorf("Expected a 'scope' flag with default [read], got %+v", flag)
	}
}
