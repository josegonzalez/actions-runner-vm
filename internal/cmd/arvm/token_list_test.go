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
	setConfigFlag(t, writeFile(t, databaseConfig(dbPath), t.TempDir(), "config.yaml"))

	var out bytes.Buffer
	tokenListCmd.SetOut(&out)
	t.Cleanup(func() {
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
	if err := os.Chmod(dbPath, 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := listTokens(t, dbPath)
	if err != nil || out != "[]\n" {
		t.Errorf("Expected [], got %q, %v", out, err)
	}
	if info, err := os.Stat(dbPath); err != nil || info.Mode().Perm() != 0o640 {
		t.Errorf("Expected a file that other users cannot read, got %v, %v", info, err)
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
	revoked, revokedSecret, err := s.CreateToken("", []string{store.ScopeRead}, 0)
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

func TestTokenList_ControlCharacters(t *testing.T) {
	const name = "a\u007fb\u009b31m\\\u202ec é"
	dbPath := filepath.Join(t.TempDir(), "state.db")
	if _, err := createToken(t, dbPath, name, []string{"read"}); err != nil {
		t.Fatal(err)
	}
	out, err := listTokens(t, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"a\u007fb\u009b31m\\\u202ec é"`) || strings.ContainsAny(out, "\u007f\u009b\u202e") {
		t.Errorf("Expected the control characters to be escaped, got %q", out)
	}
	var tokens []map[string]any
	if err := json.Unmarshal([]byte(out), &tokens); err != nil || len(tokens) != 1 || tokens[0]["name"] != name {
		t.Errorf("Expected the name as it was, got %v, %v", tokens, err)
	}
}

func TestTokenList_Errors(t *testing.T) {
	isolate(t)
	dbPath := filepath.Join(t.TempDir(), "state.db")
	if _, err := listTokens(t, dbPath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Expected an error without a database, got %v", err)
	}
	if _, err := os.Stat(dbPath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Expected no database to be created, got %v", err)
	}

	resetConfigFlag()
	if err := tokenListCmd.RunE(tokenListCmd, nil); err == nil {
		t.Error("Expected an error without a config file")
	}
}
