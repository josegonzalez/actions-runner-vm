package arvm

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// listTokens runs the command with a configuration that has no GitHub
// credentials, and returns its output.
func listTokens(t *testing.T, dbPath string) (string, error) {
	t.Helper()
	cfgFile = filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgFile, []byte("database:\n  path: "+dbPath+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	tokenListCmd.SetOut(&out)
	t.Cleanup(func() {
		cfgFile = ""
		tokenListCmd.SetOut(nil)
	})
	err := tokenListCmd.RunE(tokenListCmd, nil)
	return out.String(), err
}

func TestTokenList_WhileServerRuns(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	s, err := store.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	out, err := listTokens(t, dbPath)
	if err != nil || out != "[]\n" {
		t.Errorf("Expected [], got %q, %v", out, err)
	}

	// Tokens made by arvm token create and by the server are both listed.
	created, err := createToken(t, dbPath, "first", []string{"admin"})
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`Token ID: (\S+)\nToken: (\S+)\n`).FindStringSubmatch(created)
	if m == nil {
		t.Fatalf("Unexpected output %q", created)
	}
	revoked, revokedSecret, err := s.CreateToken("", []string{store.ScopeRead})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RevokeToken(revoked.ID); err != nil {
		t.Fatal(err)
	}

	out, err = listTokens(t, dbPath)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	for _, secret := range []string{m[2], revokedSecret} {
		sum := sha256.Sum256([]byte(secret))
		if strings.Contains(out, strings.TrimPrefix(secret, "arvm_")) || strings.Contains(out, hex.EncodeToString(sum[:])) {
			t.Errorf("Expected neither the token nor its hash, got %s", out)
		}
	}

	var tokens []map[string]any
	if err := json.Unmarshal([]byte(out), &tokens); err != nil {
		t.Fatalf("Expected JSON, got %q: %v", out, err)
	}
	if len(tokens) != 2 {
		t.Fatalf("Expected 2 tokens, got %v", tokens)
	}
	if got := tokens[0]; got["id"] != m[1] || got["name"] != "first" || got["revoked"] != false {
		t.Errorf("Expected the first token, got %v", got)
	}
	if got := tokens[1]; got["id"] != revoked.ID || got["revoked"] != true {
		t.Errorf("Expected the revoked token, got %v", got)
	}
	if _, ok := tokens[1]["name"]; ok {
		t.Errorf("Expected no name, got %v", tokens[1])
	}
}

func TestTokenList_Errors(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	if _, err := listTokens(t, dbPath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Expected an error without a database, got %v", err)
	}
	if _, err := os.Stat(dbPath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Expected no database to be created, got %v", err)
	}

	cfgFile = ""
	if err := tokenListCmd.RunE(tokenListCmd, nil); err == nil {
		t.Error("Expected an error without a config file")
	}
}
