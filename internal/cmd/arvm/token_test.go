package arvm

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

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

// A new database would let the server start, and hide an unfinished restore.
func TestTokenCreate_InterruptedRestore(t *testing.T) {
	t.Cleanup(func() { tokenCreateCmd.SilenceUsage = false })
	for _, name := range []string{"state.db.before-restore-20260101T000000Z", "state.db.restore-123"} {
		tokenCreateCmd.SilenceUsage = false
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "state.db")
		writeFile(t, "", dir, name)
		_, serveErr := store.NewLocked(dbPath, logging.New("fatal"))
		if err := os.Remove(dbPath + ".lock"); err != nil {
			t.Fatal(err)
		}
		out, err := createToken(t, dbPath, "ci", []string{"admin"})
		if err == nil || serveErr == nil || !strings.HasSuffix(err.Error(), serveErr.Error()) || !strings.Contains(err.Error(), name) || out != "" {
			t.Errorf("%s: expected the error %v, got %v, %q", name, serveErr, err, out)
		}
		if !tokenCreateCmd.SilenceUsage {
			t.Error("Expected the error without the usage")
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 1 {
			t.Errorf("%s: expected no new files, got %v, %v", name, entries, err)
		}
	}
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

// createExpiringToken is createToken with --expires-in, if there is a value.
func createExpiringToken(t *testing.T, dbPath string, expiresIn ...string) (string, error) {
	t.Helper()
	if len(expiresIn) > 0 {
		flag := tokenCreateCmd.Flags().Lookup("expires-in")
		if err := tokenCreateCmd.Flags().Set("expires-in", expiresIn[0]); err != nil {
			t.Fatal(err)
		}
		defer func() { tokenExpiresIn, flag.Changed = "", false }()
	}
	return createToken(t, dbPath, "ci", []string{"read"})
}

func TestTokenCreate_ExpiresIn(t *testing.T) {
	for lifetime, expiresIn := range map[time.Duration][]string{7 * 24 * time.Hour: {"7d"}, 0: nil} {
		t.Run(lifetime.String(), func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "state.db")
			out, err := createExpiringToken(t, dbPath, expiresIn...)
			if err != nil {
				t.Fatal(err)
			}
			s, err := store.New(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			checkToken(t, s, out, "ci", "read")
			tokens, err := s.ListTokens()
			if err != nil || len(tokens) != 1 {
				t.Fatalf("Expected one token, got %v, %v", tokens, err)
			}
			token := tokens[0]
			if lifetime == 0 {
				if token.ExpiresAt.Valid || strings.Contains(out, "Expires") {
					t.Errorf("Expected no end, got %+v, %q", token.ExpiresAt, out)
				}
				return
			}
			if got := token.ExpiresAt.Time.Sub(token.CreatedAt); got != lifetime {
				t.Errorf("Expected an end after %s, got %s", lifetime, got)
			}
			if line := "\nExpires: " + token.ExpiresAt.Time.Format("2006-01-02T15:04:05Z") + "\n"; !strings.Contains(out, line) {
				t.Errorf("Expected %q, got %q", line, out)
			}
		})
	}
}

func TestTokenCreate_InvalidExpiresIn(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	for _, expiresIn := range []string{"", "0", "0d", "-1h", "soon", "90", "200000d"} {
		out, err := createExpiringToken(t, dbPath, expiresIn)
		if err == nil || !strings.Contains(err.Error(), "invalid --expires-in") || out != "" {
			t.Errorf("%s: expected an error and no output, got %v, %q", expiresIn, err, out)
		}
	}
	s, err := store.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if tokens, err := s.ListTokens(); err != nil || len(tokens) != 0 {
		t.Errorf("Expected no token, got %v, %v", tokens, err)
	}
}

func TestTokenCreate_AfterLastAdminTokenExpired(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	s, err := store.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, secret, err := s.CreateToken("old", []string{"admin"}, time.Nanosecond)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
	if token, err := s.FindToken(secret); err != nil || token != nil {
		t.Fatalf("Expected the only admin token to have expired, got %v, %v", token, err)
	}

	out, err := createToken(t, dbPath, "new", []string{"admin"})
	if err != nil {
		t.Fatal(err)
	}
	checkToken(t, s, out, "new", "admin")
}

func TestTokenCreateFlags(t *testing.T) {
	if flag := tokenCreateCmd.Flags().Lookup("name"); flag == nil || flag.Shorthand != "n" {
		t.Errorf("Expected a 'name' flag with shorthand 'n', got %+v", flag)
	}
	if flag := tokenCreateCmd.Flags().Lookup("scope"); flag == nil || flag.DefValue != "[read]" {
		t.Errorf("Expected a 'scope' flag with default [read], got %+v", flag)
	}
	if flag := tokenCreateCmd.Flags().Lookup("expires-in"); flag == nil || flag.DefValue != "" {
		t.Errorf("Expected an 'expires-in' flag without a default, got %+v", flag)
	}
}

func TestTokenCreate_CannotPrint(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	setConfigFlag(t, writeFile(t, databaseConfig(dbPath), t.TempDir(), "config.yaml"))
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = null.Close()
		tokenCreateCmd.SetOut(nil)
		tokenCreateCmd.SilenceUsage = false
	})

	tokenCreateCmd.SetOut(null)
	if err := tokenCreateCmd.RunE(tokenCreateCmd, nil); err == nil || !strings.Contains(err.Error(), "no token was created") {
		t.Errorf("Expected an error, got %v", err)
	}
	checkMissing(t, dbPath)

	tokenCreateCmd.SetOut(writerFunc(func([]byte) (int, error) { return 0, syscall.ENOSPC }))
	if err := tokenCreateCmd.RunE(tokenCreateCmd, nil); !errors.Is(err, syscall.ENOSPC) || !strings.Contains(err.Error(), "revoke it") || !tokenCreateCmd.SilenceUsage {
		t.Errorf("Expected an error that says to revoke the token, got %v", err)
	}
}

// The database depends on the environment, so the command says which one it used.
func TestTokenCreate_PrintsDatabase(t *testing.T) {
	isolate(t)
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	path := filepath.Join(os.Getenv("HOME"), ".config", "arvm", "config.yaml")
	writeServeConfig(t, path, "", "")
	var out, stderr bytes.Buffer
	tokenCreateCmd.SetOut(&out)
	tokenCreateCmd.SetErr(&stderr)
	t.Cleanup(func() {
		tokenCreateCmd.SetOut(nil)
		tokenCreateCmd.SetErr(nil)
	})
	if err := tokenCreateCmd.RunE(tokenCreateCmd, nil); err != nil {
		t.Fatal(err)
	}
	if want := "Database: " + filepath.Join(data, "arvm", "state.db") + "\n"; stderr.String() != want || strings.Contains(out.String(), "Database") {
		t.Errorf("Expected %q only on stderr, got %q and %q", want, stderr.String(), out.String())
	}
}

func TestTokenCreate_PrintsFileOfDatabase(t *testing.T) {
	path := filepath.Join(isolate(t), "config.yaml")
	t.Chdir(t.TempDir())
	setConfigFlag(t, path)
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	tokenCreateCmd.SetOut(io.Discard)
	tokenCreateCmd.SetErr(&stderr)
	t.Cleanup(func() {
		tokenCreateCmd.SetOut(nil)
		tokenCreateCmd.SetErr(nil)
	})
	for database, want := range map[string]string{
		"a.db":                          "Database: " + dir + "/a.db\n",
		"file:b.db":                     "Database: " + dir + "/b.db\n",
		"file:" + dir + "/c%20d.db?a=b": "Database: " + dir + "/c d.db\n",
		":memory:":                      "",
	} {
		stderr.Reset()
		writeServeConfig(t, path, "", "database: {path: '"+database+"'}\n")
		if err := tokenCreateCmd.RunE(tokenCreateCmd, nil); err != nil {
			t.Fatal(err)
		}
		if stderr.String() != want {
			t.Errorf("Expected %q for %s, got %q", want, database, stderr.String())
		}
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// The command runs in a process of its own, since Go ends a program that writes to
// a closed pipe on its standard output.
func TestTokenCreate_ClosedPipe(t *testing.T) {
	if path := os.Getenv("ARVM_TEST_CLOSED_PIPE"); path != "" {
		rootCmd.SetArgs([]string{"token", "create", "--config", path})
		if Execute() != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}

	dbPath := filepath.Join(t.TempDir(), "state.db")
	path := writeFile(t, databaseConfig(dbPath), t.TempDir(), "config.yaml")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	defer func() { _ = w.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTokenCreate_ClosedPipe$")
	cmd.Env = append(os.Environ(), "ARVM_TEST_CLOSED_PIPE="+path)
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = w, &stderr
	_ = cmd.Run()

	s, err := store.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	tokens, err := s.ListTokens()
	if err != nil || len(tokens) != 1 {
		t.Fatalf("Expected one token, got %v, %v", tokens, err)
	}
	if text := stderr.String(); cmd.ProcessState.ExitCode() != 1 || !strings.Contains(text, "revoke it by its ID "+tokens[0].ID+" ") || strings.Contains(text, "arvm_") {
		t.Errorf("Expected exit code 1 and the ID, but not the token, got %s and %s", cmd.ProcessState, text)
	}
}
