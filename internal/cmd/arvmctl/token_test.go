package arvmctl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/api"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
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

// serveTokens points arvmctl at the real API, with an admin token.
func serveTokens(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	_, secret, err := s.CreateToken("admin", []string{"admin"}, 0)
	if err != nil {
		t.Fatal(err)
	}

	log := logging.New("error")
	poolMgr := pool.NewManager(nil, s, log)
	runnerMgr := runner.NewManager(s, nil, runner.Providers{}, poolMgr, runner.Options{}, log)
	server := httptest.NewServer(api.NewServer(config.APIConfig{Auth: config.AuthConfig{Mode: "required"}}, s, runnerMgr, poolMgr, dispatcher.New(1, runnerMgr, poolMgr, log), metrics.New(), log).Handler())
	t.Cleanup(server.Close)

	oldURL, oldToken := serverURL, apiToken
	serverURL, apiToken = server.URL, secret
	t.Cleanup(func() { serverURL, apiToken = oldURL, oldToken })
	return s
}

// createTokenWith runs the command with --expires-in, if there is a value.
func createTokenWith(t *testing.T, expiresIn ...string) (string, error) {
	t.Helper()
	tokenName, tokenScopes = "ci", []string{"read"}
	defer func() { tokenName = "" }()
	if len(expiresIn) > 0 {
		flag := tokenCreateCmd.Flags().Lookup("expires-in")
		if err := tokenCreateCmd.Flags().Set("expires-in", expiresIn[0]); err != nil {
			t.Fatal(err)
		}
		defer func() { tokenExpiresIn, flag.Changed = "", false }()
	}

	var out bytes.Buffer
	tokenCreateCmd.SetContext(context.Background())
	tokenCreateCmd.SetOut(&out)
	defer func() {
		tokenCreateCmd.SetOut(nil)
		tokenCreateCmd.SilenceUsage = false
	}()
	err := runTokenCreate(tokenCreateCmd, nil)
	return out.String(), err
}

func TestTokenCreate_ExpiresIn(t *testing.T) {
	for lifetime, expiresIn := range map[time.Duration][]string{7 * 24 * time.Hour: {"7d"}, 36 * time.Hour: {"1d12h"}, 0: nil} {
		t.Run(lifetime.String(), func(t *testing.T) {
			s := serveTokens(t)
			out, err := createTokenWith(t, expiresIn...)
			if err != nil {
				t.Fatal(err)
			}
			tokens, err := s.ListTokens()
			if err != nil || len(tokens) != 2 {
				t.Fatalf("Expected 2 tokens, got %v, %v", tokens, err)
			}
			token := tokens[1]
			if !strings.HasPrefix(out, "Token ID: "+token.ID+"\nToken: arvm_") || !strings.HasSuffix(out, "\nSave this token - it will not be shown again.\n") {
				t.Errorf("Unexpected output %q", out)
			}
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
	s := serveTokens(t)
	for _, expiresIn := range []string{"", "0", "0d", "-1h", "soon", "90", "200000d"} {
		out, err := createTokenWith(t, expiresIn)
		if err == nil || !strings.Contains(err.Error(), "invalid --expires-in") || out != "" {
			t.Errorf("%s: expected an error and no output, got %v, %q", expiresIn, err, out)
		}
	}
	if tokens, err := s.ListTokens(); err != nil || len(tokens) != 1 {
		t.Errorf("Expected no new token, got %v, %v", tokens, err)
	}
}

// A server or proxy that leaves out the end must not go unnoticed.
func TestTokenCreate_AnswerWithoutEnd(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"id":"t1","name":"ci","scopes":["read"],"token":"arvm_secret"}`)
	}))
	defer server.Close()
	oldURL := serverURL
	serverURL = server.URL
	defer func() { serverURL = oldURL }()

	out, err := createTokenWith(t, "7d")
	if err == nil || !strings.Contains(err.Error(), "without an end") || !strings.Contains(err.Error(), "revoke") {
		t.Errorf("Expected an error that says to revoke the token, got %v", err)
	}
	if out != "Token ID: t1\n" {
		t.Errorf("Expected only the ID, got %q", out)
	}
	if out, err := createTokenWith(t); err != nil || !strings.Contains(out, "Token: arvm_secret\n") {
		t.Errorf("Expected the token if no end was asked for, got %q, %v", out, err)
	}
}

// A server from before expires_in refuses it, so no token without an end is
// created.
func TestTokenCreate_OldServer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":"Invalid request body: json: unknown field \"expires_in\""}`)
	}))
	defer server.Close()
	oldURL := serverURL
	serverURL = server.URL
	defer func() { serverURL = oldURL }()
	if out, err := createTokenWith(t, "7d"); err == nil || !strings.Contains(err.Error(), `unknown field "expires_in"`) || out != "" {
		t.Errorf("Expected the server's reason, got %q, %v", out, err)
	}
}

func TestTokenCreate_UnprintableAnswer(t *testing.T) {
	tests := []struct {
		name      string
		id, token string
		ok        bool
	}{
		{"printable", "t1", "arvm_secret", true},
		{"escape in the ID", "t1\x1b[2J", "arvm_secret", false},
		{"line break in the ID", "t1\nToken: other", "arvm_secret", false},
		{"C1 in the token", "t1", "arvm_\u009b31m", false},
		{"direction in the token", "t1", "arvm_\u202esecret", false},
		{"delete in the token", "t1", "arvm_\u007f", false},
		{"other letters in the token", "t1", "arvm_é", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusCreated)
				json.NewEncoder(w).Encode(map[string]string{"id": tt.id, "token": tt.token})
			}))
			defer server.Close()
			oldURL := serverURL
			serverURL = server.URL
			defer func() { serverURL = oldURL }()

			var out bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetContext(context.Background())
			cmd.SetOut(&out)
			err := runTokenCreate(cmd, nil)
			if tt.ok {
				if err != nil || !strings.HasPrefix(out.String(), "Token ID: t1\nToken: arvm_secret\n") {
					t.Errorf("Expected the token, got %q, %v", out.String(), err)
				}
				return
			}
			if err == nil || out.Len() > 0 {
				t.Fatalf("Expected an error and no output, got %q, %v", out.String(), err)
			}
			if !printableASCII(err.Error()) || strings.Contains(err.Error(), "arvm_") || strings.Contains(err.Error(), "t1") {
				t.Errorf("Expected an error without the text of the server, got %q", err)
			}
		})
	}
}

func TestTokenCreate_Hint(t *testing.T) {
	const hint = ": a token may have been created; if arvmctl token list shows it, revoke it"
	closed := func(w http.ResponseWriter, r *http.Request) { panic(http.ErrAbortHandler) }
	for _, tt := range []struct {
		name     string
		status   int
		body     string
		handler  http.HandlerFunc // Instead of an answer
		mayExist bool
	}{
		{"cut off", 201, `{"id":"t1","token":"arvm_se`, nil, true},
		{"closed", 0, "", closed, true},
		{"broken end", 201, `{"id":"t1","token":"arvm_secret","expires_at":"soon"}`, nil, true},
		{"nothing", 201, `{}`, nil, true},
		{"no token", 201, `{"id":"t1"}`, nil, true},
		{"proxy", 504, "", nil, true},
		{"bad request", 400, `{"error":"x"}`, nil, false},
		{"no valid token", 401, `{"error":"x"}`, nil, false},
		{"scope", 403, `{"error":"x"}`, nil, false},
		{"server error", 500, `{"error":"x"}`, nil, false},
		{"connection refused", 0, "", nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			handler := tt.handler
			if handler == nil {
				handler = func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tt.status)
					io.WriteString(w, tt.body)
				}
			}
			server := httptest.NewServer(handler)
			defer server.Close()
			oldURL := serverURL
			serverURL = server.URL
			if tt.name == "connection refused" {
				serverURL = "http://127.0.0.1:1" // Nothing listens there
			}
			defer func() { serverURL = oldURL }()

			var out bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetContext(context.Background())
			cmd.SetOut(&out)
			err := runTokenCreate(cmd, nil)
			if err == nil || !strings.HasPrefix(err.Error(), "failed to create token: ") || strings.HasSuffix(err.Error(), hint) != tt.mayExist {
				t.Errorf("Expected an error with the hint: %t, got %v", tt.mayExist, err)
			}
			if out.Len() > 0 {
				t.Errorf("Expected no output, got %q", out.String())
			}
			if cmd.SilenceUsage != tt.mayExist {
				t.Errorf("Expected the usage to hide no hint, got %t", cmd.SilenceUsage)
			}
		})
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, syscall.ENOSPC }

// Nobody sees a token that cannot be printed.
func TestTokenCreate_CannotPrint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":"t1","token":"arvm_secret"}`)
	}))
	defer server.Close()
	oldURL := serverURL
	serverURL = server.URL
	defer func() { serverURL = oldURL }()
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(brokenWriter{})
	err := runTokenCreate(cmd, nil)
	if !errors.Is(err, syscall.ENOSPC) || !strings.Contains(err.Error(), "revoke it by its ID t1 ") || strings.Contains(err.Error(), "arvm_secret") {
		t.Errorf("Expected the ID and to revoke it, got %v", err)
	}
	if !cmd.SilenceUsage {
		t.Error("Expected no usage")
	}

	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = null.Close() }()
	server.Close() // Nothing may be sent
	cmd.SetOut(null)
	if err := runTokenCreate(cmd, nil); err == nil || !strings.Contains(err.Error(), "no token was created") {
		t.Errorf("Expected an error before the request, got %v", err)
	}
}

// The command runs in a process of its own, since the second signal ends it.
func TestTokenCreate_Interrupted(t *testing.T) {
	if url := os.Getenv("ARVM_TEST_INTERRUPT"); url != "" {
		rootCmd.SetArgs([]string{"token", "create", "--server", url})
		if Execute() != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}

	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			asked := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body) // To notice when the client is gone
				asked <- struct{}{}
				select {
				case <-r.Context().Done():
				case <-ctx.Done():
				}
			}))
			defer server.Close()

			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTokenCreate_Interrupted$")
			cmd.Env = append(os.Environ(), "ARVM_TEST_INTERRUPT="+server.URL)
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			exited := make(chan struct{})
			go func() {
				_ = cmd.Wait()
				close(exited)
			}()
			select {
			case <-asked:
				if err := cmd.Process.Signal(sig); err != nil {
					t.Error(err)
				}
			case <-exited:
				t.Error("Expected a request")
			}
			<-exited
			if cmd.ProcessState.ExitCode() != 1 || !strings.Contains(out.String(), "a token may have been created") {
				t.Errorf("Expected exit code 1 and the hint, got %s and %s", cmd.ProcessState, out.String())
			}
		})
	}
}

// The reader of the pipe ends before the answer arrives.
func TestTokenCreate_ClosedPipe(t *testing.T) {
	if url := os.Getenv("ARVM_TEST_CLOSED_PIPE"); url != "" {
		rootCmd.SetArgs([]string{"token", "create", "--server", url})
		if Execute() != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		_ = r.Close()
		rw.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(rw, `{"id":"t1","token":"arvm_secret"}`)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTokenCreate_ClosedPipe$")
	cmd.Env = append(os.Environ(), "ARVM_TEST_CLOSED_PIPE="+server.URL)
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = w, &stderr
	_ = cmd.Run()
	if text := stderr.String(); cmd.ProcessState.ExitCode() != 1 || !strings.Contains(text, "revoke it by its ID t1 ") || strings.Contains(text, "arvm_secret") {
		t.Errorf("Expected exit code 1 and the ID, but not the token, got %s and %s", cmd.ProcessState, text)
	}
}

// hangingWriter says on the standard error that it was called, and never returns.
type hangingWriter struct{}

func (hangingWriter) Write([]byte) (int, error) {
	_, _ = io.WriteString(os.Stderr, "writing")
	time.Sleep(time.Hour)
	return 0, nil
}

// The first signal only ends the request, so a command that still waits, here for
// its output, needs a second one.
func TestTokenCreate_InterruptedTwice(t *testing.T) {
	if url := os.Getenv("ARVM_TEST_INTERRUPT_TWICE"); url != "" {
		rootCmd.SetArgs([]string{"token", "create", "--server", url})
		rootCmd.SetOut(hangingWriter{})
		_ = Execute()
		os.Exit(0)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":"t1","token":"arvm_secret"}`)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTokenCreate_InterruptedTwice$")
	cmd.Env = append(os.Environ(), "ARVM_TEST_INTERRUPT_TWICE="+server.URL)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready := make([]byte, len("writing"))
	if _, err := io.ReadFull(stderr, ready); err != nil || string(ready) != "writing" {
		t.Errorf("Expected the command to write the token, got %q, %v", ready, err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	// More than two, since the first one takes effect a moment later
	for signals := 0; ; signals++ {
		if err := cmd.Process.Signal(syscall.SIGINT); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Error(err)
		}
		select {
		case <-exited:
			if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); !ok || status.Signal() != syscall.SIGINT || signals == 0 {
				t.Errorf("Expected the second signal to end the program, got %s after %d more", cmd.ProcessState, signals)
			}
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}
