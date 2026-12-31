package arvm

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/spf13/cobra"
)

// TestMain keeps the tests away from the configuration of the developer.
func TestMain(m *testing.M) {
	os.Exit(runIsolated(m))
}

func runIsolated(m *testing.M) int {
	dir, err := os.MkdirTemp("", "arvm-home")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	// An empty variable counts as unset.
	for name, value := range map[string]string{"HOME": dir, "XDG_CONFIG_HOME": "", "XDG_DATA_HOME": ""} {
		if err := os.Setenv(name, value); err != nil {
			panic(err)
		}
	}
	systemConfigDir = filepath.Join(dir, "etc")
	return m.Run()
}

// isolate gives the test an empty home directory and an empty replacement of
// /etc/arvm.
func isolate(t *testing.T) (home string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME"} {
		t.Setenv(name, "") // restores the variable after the test
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	saved := systemConfigDir
	systemConfigDir = t.TempDir()
	t.Cleanup(func() { systemConfigDir = saved })
	return home
}

// setConfigFlag sets --config as if it was given on the command line.
func setConfigFlag(t *testing.T, path string) {
	t.Helper()
	if err := rootCmd.PersistentFlags().Set("config", path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(resetConfigFlag)
}

func resetConfigFlag() {
	cfgFile = ""
	rootCmd.PersistentFlags().Lookup("config").Changed = false
}

// execute runs arvm with the given arguments, and returns its output.
func execute(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := executeTo(&out, args...)
	return out.String(), err
}

// executeTo is execute for another output.
func executeTo(out io.Writer, args ...string) error {
	rootCmd.SetArgs(args)
	rootCmd.SetOut(out)
	rootCmd.SetErr(out)
	defer func() {
		rootCmd.SetArgs(nil)
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
		resetConfigFlag()
	}()
	return rootCmd.Execute()
}

func writeFile(t *testing.T, content string, elem ...string) string {
	t.Helper()
	path := filepath.Join(elem...)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func checkMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Expected %s not to be created, got %v", path, err)
	}
}

func checkPrivateDir(t *testing.T, path string) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Errorf("Expected a directory with mode 0700, got %v", fi.Mode())
	}
}

// databaseConfig is a configuration that uses the database at path.
func databaseConfig(path string) string {
	return "database:\n  path: " + path + "\n"
}

func TestConfigSearch(t *testing.T) {
	home := isolate(t)
	fakeOwnership(t, 1000, nil, nil)
	user, system, other := filepath.Join(home, "user.db"), filepath.Join(home, "system.db"), filepath.Join(home, "other.db")
	otherConfig := writeFile(t, databaseConfig(other), home, "other.yaml")

	// Every command that takes --config searches for the file without it.
	for _, args := range [][]string{{"serve"}, {"token", "create"}, {"token", "list"}, {"shell", "x"}, {"scale-set", "prune"}, {"instance", "prune"}, {"database", "backup", "x"}, {"database", "restore", "x"}} {
		_, err := execute(t, args...)
		if err == nil || !strings.Contains(err.Error(), filepath.Join(home, ".config/arvm")) || !strings.Contains(err.Error(), systemConfigDir) {
			t.Errorf("%v: expected an error that lists both directories, got %v", args, err)
		}
	}

	writeFile(t, databaseConfig(system), systemConfigDir, "config.yaml")
	if _, err := execute(t, "token", "create"); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if _, err := os.Stat(system); err != nil {
		t.Errorf("Expected the file in the system directory to be used: %v", err)
	}

	writeFile(t, databaseConfig(user), home, ".config/arvm/config.yaml")
	if out, err := execute(t, "token", "list"); err == nil {
		t.Errorf("Expected the missing database of the user's file, got %q", out)
	}
	checkMissing(t, other)
	if _, err := execute(t, "token", "create", "--config", otherConfig); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("Expected the file given with --config to be used: %v", err)
	}
	checkMissing(t, user)
	if _, err := execute(t, "token", "create"); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if out, err := execute(t, "token", "list"); err != nil || !strings.Contains(out, `"id"`) {
		t.Errorf("Expected the token in the database of the user's file, got %q, %v", out, err)
	}
}

func TestConfigSearch_EmptyFlag(t *testing.T) {
	home := isolate(t)
	writeFile(t, "", home, ".config/arvm/config.yaml")
	for _, args := range [][]string{{"serve"}, {"token", "create"}, {"token", "list"}} {
		if _, err := execute(t, append(args, "--config", "")...); err == nil || !strings.Contains(err.Error(), "config path is required") {
			t.Errorf("%v: expected the error for an empty path, got %v", args, err)
		}
	}
	checkMissing(t, filepath.Join(home, ".local"))
}

// A file that cannot be read must not make arvm use the one in /etc/arvm.
func TestConfigSearch_UnreadableFile(t *testing.T) {
	home := isolate(t)
	path := filepath.Join(home, ".config/arvm/config.yaml")
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, databaseConfig(filepath.Join(home, "system.db")), systemConfigDir, "config.yaml")

	if _, err := execute(t, "token", "create"); err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("Expected an error for %s, got %v", path, err)
	}
	checkMissing(t, filepath.Join(home, "system.db"))
}

func TestTokenCreate_CreatesUserDataDir(t *testing.T) {
	home := isolate(t)
	fakeOwnership(t, 1000, nil, nil)
	writeFile(t, "", home, ".config/arvm/config.yaml")

	if _, err := execute(t, "token", "create"); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	checkPrivateDir(t, filepath.Join(home, ".local/share/arvm"))
	if _, err := os.Stat(filepath.Join(home, ".local/share/arvm/state.db")); err != nil {
		t.Error(err)
	}
}

// The data directory only matters if something is kept in it.
func TestTokenCreate_UnusableUserDataDir(t *testing.T) {
	for name, tt := range map[string]struct {
		unusable func(t *testing.T, home string)
		want     string
	}{
		"read-only": {func(t *testing.T, home string) {
			if os.Geteuid() == 0 {
				t.Skip("root can write to a read-only directory")
			}
			dir := filepath.Join(home, "read-only")
			if err := os.Mkdir(dir, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Setenv("XDG_DATA_HOME", dir)
		}, "failed to create the data directory"},
		"unknown": {func(t *testing.T, home string) {
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
			t.Setenv("HOME", "")
		}, "no data directory"},
	} {
		t.Run(name, func(t *testing.T) {
			home := isolate(t)
			fakeOwnership(t, 1000, nil, nil)
			tt.unusable(t, home)
			db := filepath.Join(home, "x.db")
			firecracker := "backends:\n  - name: fc\n    type: firecracker\n"

			for _, content := range []string{"", databaseConfig(db) + firecracker} {
				writeFile(t, content, home, ".config/arvm/config.yaml")
				if _, err := execute(t, "token", "create"); err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Errorf("With %q: expected an error with %q, got %v", content, tt.want, err)
				}
			}
			checkMissing(t, db)

			writeFile(t, databaseConfig(db)+firecracker+"    settings:\n      data_dir: "+home+"\n", home, ".config/arvm/config.yaml")
			if _, err := execute(t, "token", "create"); err != nil {
				t.Errorf("Unexpected error: %v", err)
			}
			if _, err := os.Stat(db); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestTokenCreate_UnusedUserDataDir(t *testing.T) {
	home := isolate(t)
	fakeOwnership(t, 1000, nil, nil)
	writeFile(t, databaseConfig(filepath.Join(home, "x.db")), home, ".config/arvm/config.yaml")
	if _, err := execute(t, "token", "create"); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	checkMissing(t, filepath.Join(home, ".local"))
}

func TestTokenCreate_RootDoesNotCreateUserDataDir(t *testing.T) {
	home := isolate(t)
	fakeOwnership(t, 0, nil, nil)
	writeFile(t, "", home, ".config/arvm/config.yaml")

	if _, err := execute(t, "token", "create"); err == nil || !strings.Contains(err.Error(), "does not exist, so its owner is unknown") {
		t.Errorf("Expected an error that the directory does not exist, got %v", err)
	}
	checkMissing(t, filepath.Join(home, ".local"))
}

func TestTokenCreate_DoesNotCreateOtherDataDir(t *testing.T) {
	home := isolate(t)
	fakeOwnership(t, 1000, nil, nil)
	missing := filepath.Join(home, "missing")
	writeFile(t, "global:\n  data_dir: "+missing+"\n", home, ".config/arvm/config.yaml")

	if _, err := execute(t, "token", "create"); err == nil {
		t.Error("Expected an error for a data_dir that does not exist")
	}
	checkMissing(t, missing)
	checkMissing(t, filepath.Join(home, ".local"))
}

func TestTokenList_CreatesNothing(t *testing.T) {
	home := isolate(t)
	writeFile(t, "", home, ".config/arvm/config.yaml")

	if _, err := execute(t, "token", "list"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Expected an error without a database, got %v", err)
	}
	checkMissing(t, filepath.Join(home, ".local"))
}

func TestServe_CreatesUserDataDir(t *testing.T) {
	home := isolate(t)
	// The missing user data file stops the server before it uses GitHub or a
	// backend.
	missing := filepath.Join(home, "missing.yaml")
	writeFile(t, `
github:
  app_id: 1
  installation_id: 1
  private_key: invalid
  scope: {type: organization, name: o}
backends:
  - {name: b, type: orbstack}
pools:
  - name: p
    backend: b
    labels: [l]
    instance: {image: i, user_data: `+missing+`}
`, home, ".config/arvm/config.yaml")

	if _, err := execute(t, "serve"); err == nil || !strings.Contains(err.Error(), missing) {
		t.Errorf("Expected an error for the user data file, got %v", err)
	}
	checkPrivateDir(t, filepath.Join(home, ".local/share/arvm"))
}

// checkNoUsage runs a command whose configuration is invalid, and expects the
// error without the usage text.
func checkNoUsage(t *testing.T, cmd *cobra.Command, path, want string, args ...string) {
	t.Helper()
	cmd.SilenceUsage = false
	defer func() { cmd.SilenceUsage = false }()
	out, err := execute(t, append(args, "--config", path)...)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%v: expected an error with %q, got %v", args, want, err)
	}
	if !strings.Contains(out, want) || strings.Contains(out, "Usage:") {
		t.Errorf("%v: expected %q without the usage text, got %q", args, want, out)
	}
}

func TestInvalidConfig(t *testing.T) {
	home := isolate(t)
	fakeOwnership(t, 1000, nil, nil)
	database := filepath.Join(home, "state.db")

	unknown := writeFile(t, databaseConfig(database)+"databse: {}\napi: {atuh: {}}\n", home, "unknown.yaml")
	const want = "2 problems:\napi.atuh: unknown setting, did you mean auth?\ndatabse: unknown setting, did you mean database?"
	checkNoUsage(t, serveCmd, unknown, want, "serve")
	checkNoUsage(t, tokenCreateCmd, unknown, want, "token", "create")
	checkNoUsage(t, tokenListCmd, unknown, want, "token", "list")
	checkMissing(t, database)

	// Validate finds this one
	incomplete := writeFile(t, databaseConfig(database), home, "incomplete.yaml")
	checkNoUsage(t, serveCmd, incomplete, "a github or gitea section is required", "serve")

	// Other mistakes still print it
	if out, err := execute(t, "serve", "--unknown"); err == nil || !strings.Contains(out, "Usage:") {
		t.Errorf("Expected the usage text for an unknown flag, got %q and %v", out, err)
	}
}

// Only the database path matters to the token commands.
func TestTokenList_IncompleteConfig(t *testing.T) {
	home := isolate(t)
	fakeOwnership(t, 1000, nil, nil)
	path := writeFile(t, databaseConfig(filepath.Join(home, "state.db")), home, "config.yaml")
	empty := writeFile(t, "", home, ".config/arvm/config.yaml")
	for _, path := range []string{path, empty} {
		for _, command := range []string{"create", "list"} {
			if _, err := execute(t, "token", command, "--config", path); err != nil {
				t.Errorf("%s with %s: unexpected error: %v", command, path, err)
			}
		}
	}
}

// The host of a backend can answer with anything.
func TestServe_ErrorOfBackend(t *testing.T) {
	home := isolate(t)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyFile := writeFile(t, string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})), home, "key.pem")
	bin := filepath.Join(home, "bin")
	tool := writeFile(t, "#!/bin/sh\n{ echo start; head -c 100000 /dev/zero | tr '\\0' x; printf '\\033[2J\\351 refused\\n'; } >&2\nexit 1\n", bin, "incus")
	if err := os.Chmod(tool, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	path := writeFile(t, `
github:
  app_id: 1
  installation_id: 1
  private_key_path: `+keyFile+`
  scope: {type: organization, name: o}
api: {listen: "127.0.0.1:0"}
database: {path: `+filepath.Join(home, "state.db")+`}
backends:
  - {name: b, type: incus-vm}
pools:
  - {name: p, backend: b, labels: [l], max_runners: 1, ephemeral: true, instance: {image: i}}
`, home, "config.yaml")

	out, err := execute(t, "serve", "--config", path)
	if err == nil {
		t.Fatal("Expected an error")
	}
	for _, text := range []string{err.Error(), out} {
		if !strings.HasSuffix(strings.TrimSpace(text), "x?[2J? refused") || !strings.Contains(text, "backend b") || strings.Contains(text, "start") || strings.Contains(text, "\x1b") || !utf8.ValidString(text) || len(text) > 2500 {
			t.Errorf("Expected the end of the error without control characters, got %d bytes: %q", len(text), text)
		}
	}
}
