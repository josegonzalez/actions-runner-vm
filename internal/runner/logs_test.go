package runner

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// addStarted stores a runner that was started in its instance.
func addStarted(t *testing.T, s *store.Store, id string, state State) {
	t.Helper()
	addStored(t, s, id, state, time.Hour)
	if _, err := s.DB().Exec("UPDATE runners SET instance_id = id, github_runner_id = 42 WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}
}

func getLogs(t *testing.T, m *Manager, id string) string {
	t.Helper()
	logs, err := m.GetLogs(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return logs
}

func TestDeletionSavesOutputOnce(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name   string
		state  State
		remove func(m *Manager) error
	}{
		{"job completed", StateBusy, func(m *Manager) error {
			event := types.JobEvent{RequestID: 5, RunnerName: "r1", Result: "succeeded"}
			return errors.Join(m.JobCompleted(ctx, event), m.JobCompleted(ctx, event))
		}},
		{"API", StateIdle, func(m *Manager) error { return m.Delete(ctx, "r1") }},
		{"reconcile", StateIdle, func(m *Manager) error { m.check(ctx); return nil }},
		{"stale", StateTerminating, func(m *Manager) error { m.check(ctx); return nil }},
		{"failed", StateFailed, func(m *Manager) error {
			m.check(ctx)
			m.wg.Wait()
			later(m, 6*time.Minute)
			m.check(ctx)
			return nil
		}},
		{"interrupted", StateRegistering, func(m *Manager) error {
			m.ghClient.(*fakeGitHub).known["r1"] = true
			return m.Start(ctx)
		}},
		{"retry", StateIdle, func(m *Manager) error {
			// The output is saved, but the instance cannot be deleted
			r, err := m.store.GetRunner("r1")
			if err != nil {
				return err
			}
			_ = m.saveRemains(ctx, r)
			return m.Delete(ctx, "r1")
		}},
		{"canceled", StateIdle, func(m *Manager) error {
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			if err := m.Delete(canceled, "r1"); err != nil && !errors.Is(err, ErrDeleting) {
				return err
			}
			return nil
		}},
		{"concurrent", StateIdle, func(m *Manager) error {
			var wg sync.WaitGroup
			for range 4 {
				wg.Go(func() { _ = m.Delete(ctx, "r1") })
			}
			wg.Wait()
			return nil
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, s, b, _ := setupLifecycle(t)
			addStarted(t, s, "r1", tt.state)
			b.instance.Append("Listening for Jobs\nJob completed\n")
			if err := tt.remove(m); err != nil {
				t.Fatal(err)
			}
			m.Stop()
			m.wg.Wait()

			if m.Get("r1") != nil || b.instance.Deletes() == 0 {
				t.Fatal("Expected the runner and its instance to be deleted")
			}
			want := "[runner] Listening for Jobs\n[runner] Job completed\n"
			if got := getLogs(t, m, "r1"); got != want {
				t.Errorf("Expected %q, got %q", want, got)
			}
		})
	}
}

func TestUnreadableOutputDoesNotPreventDeletion(t *testing.T) {
	hang := make(chan struct{})
	defer close(hang)

	tests := []struct {
		name string
		read func(ctx context.Context) (*types.ExecResult, error)
	}{
		{"hung", func(ctx context.Context) (*types.ExecResult, error) { <-hang; return nil, errors.New("hung") }},
		{"gone", func(ctx context.Context) (*types.ExecResult, error) { return nil, errors.New("no such instance") }},
		{"failing", func(ctx context.Context) (*types.ExecResult, error) {
			return &types.ExecResult{ExitCode: 127, Stderr: "sh: not found"}, nil
		}},
		{"empty", func(ctx context.Context) (*types.ExecResult, error) { return &types.ExecResult{}, nil }},
		{"negative", func(ctx context.Context) (*types.ExecResult, error) {
			return &types.ExecResult{Stdout: "-5\nhello\n"}, nil
		}},
		{"overflow", func(ctx context.Context) (*types.ExecResult, error) {
			return &types.ExecResult{Stdout: "9223372036854775807\nhello\n"}, nil
		}},
		{"too long", func(ctx context.Context) (*types.ExecResult, error) {
			return &types.ExecResult{Stdout: "0\n" + strings.Repeat("x", maxLogBytes+1)}, nil
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, s, b, _ := setupLifecycle(t)
			m.logTimeout = 50 * time.Millisecond
			addStarted(t, s, "r1", StateIdle)
			b.instance.OnRead(tt.read)

			if got := getLogs(t, m, "r1"); !strings.HasPrefix(got, "[error] failed to read") {
				t.Errorf("Expected the logs to say why there is no output, got %q", got)
			}

			start := time.Now()
			if err := m.Delete(context.Background(), "r1"); err != nil {
				t.Fatal(err)
			}
			if elapsed := time.Since(start); elapsed > 5*time.Second {
				t.Errorf("Expected the deletion not to wait, took %s", elapsed)
			}
			if m.Get("r1") != nil || b.instance.Deletes() != 1 {
				t.Error("Expected the runner and its instance to be deleted")
			}
			if _, err := m.GetLogs(context.Background(), "r1"); !errors.Is(err, ErrNotFound) {
				t.Errorf("Expected no logs, got %v", err)
			}
		})
	}
}

func TestSavingDoesNotHoldTheMutex(t *testing.T) {
	m, s, b, _ := setupLifecycle(t)
	addStarted(t, s, "r1", StateIdle)
	addStarted(t, s, "r2", StateIdle)
	b.instance.OnRead(func(ctx context.Context) (*types.ExecResult, error) {
		return &types.ExecResult{Stdout: "0 6 0 0 0 0 0\n\nhello\n"}, m.JobStarted(types.JobEvent{RequestID: 5, RunnerName: "r2"})
	})
	if err := m.Delete(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if got := getLogs(t, m, "r1"); got != "[runner] hello\n" {
		t.Errorf("Unexpected logs: %q", got)
	}
}

func TestOutputSizeLimit(t *testing.T) {
	m, s, b, _ := setupLifecycle(t)
	addStarted(t, s, "r1", StateIdle)
	b.instance.Append(strings.Repeat("a line of output\n", maxLogBytes/10) + "the end\n")

	check := func(logs string) {
		t.Helper()
		if !strings.HasPrefix(logs, "[runner] (earlier output was cut)\n[runner] a line of output\n") || !strings.HasSuffix(logs, "\n[runner] the end\n") {
			t.Errorf("Unexpected logs: %.100q", logs)
		}
		if size := len(strings.ReplaceAll(logs, "[runner] ", "")); size > maxLogBytes+100 {
			t.Errorf("Expected at most %d bytes, got %d", maxLogBytes, size)
		}
	}
	live := getLogs(t, m, "r1")
	check(live)
	if err := m.Delete(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if saved := getLogs(t, m, "r1"); saved != live {
		t.Error("Expected the saved output to equal the live output")
	}

	m.addLog("r2", logLevelSetup, strings.Repeat("x", 10)+"\n"+strings.Repeat("a line of output\n", maxLogBytes/10))
	logs := getLogs(t, m, "r2")
	if !strings.Contains(logs, "[setup] (earlier output was cut)\n") || strings.Contains(logs, "xxx") {
		t.Errorf("Unexpected logs: %.100q", logs)
	}
}

func TestProvisioningLogs(t *testing.T) {
	m, _, b, _ := setupLifecycle(t)
	b.instance.SetConsole("booting")
	b.results = map[string]*types.ExecResult{installScript: {Stdout: "unpacking\ndone", Stderr: "a warning\n"}}
	r := create(t, m)
	b.instance.Append("Listening for Jobs\n")

	logs := getLogs(t, m, r.ID)
	for _, want := range []string{"Z] [setup] unpacking\n", "Z] [setup] done\n", "Z] [setup] a warning\n", "\n[runner] Listening for Jobs\n"} {
		if strings.Count(logs, want) != 1 {
			t.Errorf("Expected %q once in %q", want, logs)
		}
	}
	if strings.Contains(logs, "booting") {
		t.Errorf("Expected no console log without a failure, got %q", logs)
	}
}

// Only the logs of the runner have a long output. It cannot add lines to arvm's own.
func TestProvisioningFailure_LongOutput(t *testing.T) {
	tt := newTracked(t)
	reason := "the runner does not start: "
	output := strings.Repeat("ä", 5000) + "\nmiddle\n" + strings.Repeat("ö", 5000) + "\nlast lines"
	tt.b.results = map[string]*types.ExecResult{installScript: {Stderr: reason + output, ExitCode: 1}}
	id := tt.start()
	tt.m.wg.Wait()

	message := tt.m.Get(id).ErrorMessage
	if len(message) > 5<<10 || !utf8.ValidString(message) || strings.Contains(message, "middle") ||
		!strings.HasPrefix(message, "failed to install runner: install script failed with exit code 1: "+reason+"ä") || !strings.HasSuffix(message, "ö\nlast lines") {
		t.Errorf("Unexpected message of %d bytes: %.100q", len(message), message)
	}
	var event string
	if err := tt.s.DB().QueryRow("SELECT data FROM events WHERE event_type = 'runner_failed'").Scan(&event); err != nil || strings.Contains(event, "middle") {
		t.Errorf("Expected a short event, got %d bytes, %v", len(event), err)
	}
	if logs := getLogs(t, tt.m, id); !strings.Contains(logs, "middle") {
		t.Error("Expected the logs of the runner to have the whole output")
	}
	for line := range strings.Lines(tt.log.String()) {
		if !strings.HasPrefix(line, "{") {
			t.Errorf("Expected only entries of arvm in its log, got %.100q", line)
		}
		if strings.Contains(line, "last line") && !strings.Contains(line, `"message":"Failed to set up a runner"`) {
			t.Errorf("Expected a fixed message, got %.200q", line)
		}
	}
}

func TestProvisioningFailureLogs(t *testing.T) {
	m, _, b, _ := setupLifecycle(t)
	b.instance.SetConsole("kernel panic\n")
	b.results = map[string]*types.ExecResult{installScript: {Stdout: "downloading\n", Stderr: "no space left", ExitCode: 1}}
	r := create(t, m)

	logs := getLogs(t, m, r.ID)
	last := -1
	for _, want := range []string{"Z] [setup] downloading\n", "Z] [error] failed to install runner: install script failed with exit code 1: no space left\n", "Z] [console] kernel panic\n"} {
		i := strings.Index(logs, want)
		if i <= last || strings.Count(logs, want) != 1 {
			t.Errorf("Expected %q once and in order in %q", want, logs)
		}
		last = i
	}

	if err := m.Delete(context.Background(), r.ID); err != nil {
		t.Fatal(err)
	}
	if got := getLogs(t, m, r.ID); got != logs {
		t.Errorf("Expected the logs to stay, got %q", got)
	}
}

// fakeEncodedJITConfig looks like a real one, with names of hidden files as keys.
func fakeEncodedJITConfig() string {
	return base64.StdEncoding.EncodeToString([]byte(`{".runner":"` + strings.Repeat("c2VjcmV0", 500) + `",".credentials":"e30="}`))
}

func TestJITConfigIsNeverStoredOrReturned(t *testing.T) {
	real := fakeEncodedJITConfig()
	for name, secret := range map[string]string{"real": real, "other format": "some-other-format-of-the-config"} {
		for _, exitCode := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s, exit code %d", name, exitCode), func(t *testing.T) {
				m, s, b, gh := setupLifecycle(t)
				gh.onRemove = func(context.Context, string) (types.Removal, error) { return types.RemovalDone, nil }
				log := &syncBuffer{}
				m.log = logging.NewWithOutput("debug", log)
				b.results = map[string]*types.ExecResult{startScript: {Stderr: "bad config " + secret + "\n", ExitCode: exitCode}}
				b.instance.SetConsole("console " + secret + "\n")
				b.instance.Append("config: " + secret + "\nnext line\ncut " + secret[:len(secret)-5])

				id, err := m.CreateRunner(context.Background(), "test-pool", func(ctx context.Context, name string) (*types.JITConfig, error) {
					return &types.JITConfig{RunnerID: 42, Encoded: secret}, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				m.wg.Wait()

				check := func(where, text string) {
					t.Helper()
					if strings.Contains(text, secret[:24]) || strings.Contains(text, secret[len(secret)-24:]) {
						t.Errorf("Found the JIT config in %s", where)
					}
				}
				r := m.Get(id)
				if (r.State == StateFailed) != (exitCode != 0) {
					t.Fatalf("Unexpected runner: %+v", r)
				}
				check("the error message", r.ErrorMessage)
				check("live logs", getLogs(t, m, id))
				check("arvm's log", log.String())
				if err := m.Delete(context.Background(), id); err != nil {
					t.Fatal(err)
				}
				logs := getLogs(t, m, id)
				check("saved logs", logs)
				if !strings.Contains(logs, "\n[runner] next line\n") {
					t.Errorf("Expected the other lines to be kept, got %.200q", logs)
				}
				if _, ok := m.jitConfigs.Load(id); ok {
					t.Error("Expected the JIT config to be forgotten")
				}

				// Includes data that was overwritten
				var path string
				if err := s.DB().QueryRow("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&path); err != nil {
					t.Fatal(err)
				}
				for _, file := range []string{path, path + "-wal"} {
					data, err := os.ReadFile(file)
					if err != nil {
						t.Fatal(err)
					}
					check(filepath.Base(file), string(data))
				}
			})
		}
	}
}

// The start script can fail although its runner is not marked as failed.
func TestJITConfigIsNeverLogged(t *testing.T) {
	for config, secret := range map[string]string{"real": fakeEncodedJITConfig(), "other format": "some-other-format-of-the-config"} {
		for name, setup := range map[string]func(tt *tracked, cancel func()){
			"has a job": func(tt *tracked, _ func()) { tt.answer(types.RemovalHasJob, nil) },
			"unknown":   func(tt *tracked, _ func()) { tt.answer(types.RemovalUnknown, nil) },
			"stopping":  func(tt *tracked, cancel func()) { tt.b.onStart = cancel },
			"deleted": func(tt *tracked, _ func()) {
				tt.b.onStart = func() {
					runners, _ := tt.s.ListRunners("", "")
					event := types.JobEvent{RequestID: 5, RunnerName: runners[0].Name}
					if err := tt.m.JobCompleted(context.Background(), event); err != nil {
						tt.Error(err)
					}
					waitFor(tt.T, func() bool { return tt.m.Get(runners[0].ID) == nil })
				}
			},
		} {
			t.Run(config+", "+name, func(t *testing.T) {
				tt := newTracked(t)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				setup(tt, cancel)
				tt.b.results = map[string]*types.ExecResult{startScript: {Stderr: "bad config " + secret + "\n", ExitCode: 1}}
				if _, err := tt.m.CreateRunner(ctx, "test-pool", func(context.Context, string) (*types.JITConfig, error) {
					return &types.JITConfig{RunnerID: 42, Encoded: secret}, nil
				}); err != nil {
					t.Fatal(err)
				}
				tt.m.wg.Wait()
				if log := tt.log.String(); !strings.Contains(log, "bad config ***") || strings.Contains(log, secret[:24]) {
					t.Errorf("Expected the log to have the error without the JIT config, got %s", log)
				}
			})
		}
	}
}

func TestJITConfigIsHiddenAfterRestart(t *testing.T) {
	m, s, b, _ := setupLifecycle(t)
	addStarted(t, s, "r1", StateIdle)
	secret := fakeEncodedJITConfig()
	// The limit cuts the first line within the config
	b.instance.Append(secret + "\n" + strings.Repeat("x", maxLogBytes-101) + "\n" + secret[:99] + "\n")
	if logs := getLogs(t, m, "r1"); strings.Contains(logs, secret[:24]) || strings.Contains(logs, secret[len(secret)-24:]) {
		t.Error("Found a part of the JIT config")
	}

	b.instance.Append("config: " + secret + "\n")
	if logs := getLogs(t, m, "r1"); strings.Contains(logs, secret[:24]) || !strings.Contains(logs, "config: ***") {
		t.Error("Expected the JIT config to be masked")
	}
}

func TestCleanOutput(t *testing.T) {
	tests := []struct{ text, want string }{
		{"plain\ttext é 😀\n", "plain\ttext é 😀\n"},
		{"a\r\nb\rc", "a \nb c"},
		{"nul\x00 esc\x1b[31m bell\a del\x7f", "nul? esc?[31m bell? del?"},
		{"invalid \xff\xc3( end \xe2\x82", "invalid ??( end ??"},
		{"C1 \u009b31m", "C1 ??31m"},
		{"bidi \u202e", "bidi ???"},
		{"the secret", "the ******"},
		{"secret secret", "****** ******"},
		{"\ufffd", "\ufffd"},
	}
	for _, tt := range tests {
		got := cleanOutput(tt.text, "secret")
		if got != tt.want {
			t.Errorf("cleanOutput(%q) = %q, want %q", tt.text, got, tt.want)
		}
		if len(got) != len(tt.text) {
			t.Errorf("cleanOutput(%q) changed the length", tt.text)
		}
	}
}

func TestLinesCannotPassForOtherEntries(t *testing.T) {
	m, s, b, _ := setupLifecycle(t)
	addStarted(t, s, "r1", StateIdle)
	b.instance.Append("a\n[error] fake\rb\n")
	if got, want := getLogs(t, m, "r1"), "[runner] a\n[runner] [error] fake b\n"; got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}
}

// TestReadLogScript runs the script that the other tests imitate.
func TestReadLogScript(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		path            string
		position, limit int
		want            string
	}{
		{path, 0, 100, "0\n0123456789"},
		{path, 0, 10, "0\n0123456789"},
		{path, 4, 100, "4\n456789"},
		{path, 0, 3, "7\n789"},
		{path, 8, 3, "8\n89"},
		{path, 10, 3, "10\n"},
		{path, 20, 3, "20\n"},
		{path + "-missing", 5, 3, "5\n"},
		{filepath.Dir(path), 0, 3, "0\n"},
	}
	for _, tt := range tests {
		output, err := exec.Command("sh", "-c", readLogScript, "logs", tt.path, strconv.Itoa(tt.position), strconv.Itoa(tt.limit)).Output()
		if err != nil {
			t.Fatal(err)
		}
		if string(output) != tt.want {
			t.Errorf("Position %d, limit %d: expected %q, got %q", tt.position, tt.limit, tt.want, output)
		}
	}
}

// The runner would use the registration in these files instead of its new one.
func TestStartScript_MigratedRegistration(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{".runner_migrated", ".credentials_migrated", ".env"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Also if it is a directory
	if err := os.Remove(filepath.Join(dir, ".runner_migrated")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, ".runner_migrated"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeScript(t, filepath.Join(dir, "run.sh"), "ls -A >found\nmv found started")
	script := startScriptIn(dir, filepath.Join(dir, "log"), startScript)
	cmd := exec.Command("bash", "-c", script)
	cmd.Stdin = strings.NewReader("config\n")
	if output, err := cmd.CombinedOutput(); err != nil || len(output) != 0 {
		t.Fatalf("Unexpected result: %v, %q", err, output)
	}
	started := filepath.Join(dir, "started")
	waitFor(t, func() bool { _, err := os.Stat(started); return err == nil })
	files, err := os.ReadFile(started)
	if err != nil || strings.Contains(string(files), "_migrated") || !strings.Contains(string(files), ".env") {
		t.Errorf("Expected only the files of the registration to be deleted, got %q, %v", files, err)
	}
}

func TestStartScript(t *testing.T) {
	for _, writable := range []bool{true, false} {
		t.Run(fmt.Sprintf("writable %t", writable), func(t *testing.T) {
			dir := t.TempDir()
			log := filepath.Join(dir, "log")
			if !writable {
				log = filepath.Join(dir, "missing", "log")
			}
			run := "#!/bin/sh\necho \"out $ACTIONS_RUNNER_INPUT_JITCONFIG\"\necho err >&2\ntouch started\nsleep 5\n"
			if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte(run), 0o700); err != nil {
				t.Fatal(err)
			}

			script := startScriptIn(dir, log, startScript)
			cmd := exec.Command("bash", "-c", script)
			cmd.Stdin = strings.NewReader("config\n")
			start := time.Now()
			// Waits until nothing has the output open
			if output, err := cmd.CombinedOutput(); err != nil || len(output) != 0 {
				t.Fatalf("Unexpected result: %v, %q", err, output)
			}
			if elapsed := time.Since(start); elapsed > 4*time.Second {
				t.Errorf("Expected the script not to wait for the runner, took %s", elapsed)
			}

			waitFor(t, func() bool { _, err := os.Stat(filepath.Join(dir, "started")); return err == nil })
			if writable {
				if data, _ := os.ReadFile(log); string(data) != "out config\nerr\n" {
					t.Errorf("Unexpected log: %q", data)
				}
			}
		})
	}
}

func waitFor(t *testing.T, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatal("Timeout")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestReadsDuringDeletion checks that logs are complete and free of duplicates
// while a runner prints, is followed and is deleted.
func TestReadsDuringDeletion(t *testing.T) {
	const lines = 200
	for range 5 {
		m, s, b, _ := setupLifecycle(t)
		m.followEvery = time.Millisecond
		addStarted(t, s, "r1", StateBusy)
		if err := s.AddRunnerLog("r1", logLevelSetup, "installed", 0); err != nil {
			t.Fatal(err)
		}

		var want strings.Builder
		for i := range lines {
			fmt.Fprintf(&want, "[runner] line %d\n", i)
		}

		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				var got strings.Builder
				if err := m.FollowLogs(context.Background(), "r1", func(text string) error {
					got.WriteString(text)
					return nil
				}); err != nil {
					t.Errorf("Unexpected error: %v", err)
				}
				_, output, _ := strings.Cut(got.String(), "[setup] installed\n")
				if output != want.String() {
					t.Errorf("Followed unexpected logs: %q", got.String())
				}
			})
		}
		wg.Go(func() {
			for {
				logs, err := m.GetLogs(context.Background(), "r1")
				if err != nil {
					t.Errorf("Unexpected error: %v", err)
					return
				}
				_, output, _ := strings.Cut(logs, "[setup] installed\n")
				// The last line may still be incomplete
				if !strings.HasPrefix(want.String(), strings.TrimSuffix(output, "\n")) {
					t.Errorf("Read unexpected logs: %q", logs)
					return
				}
				if output == want.String() && m.Get("r1") == nil {
					return
				}
			}
		})

		for i := range lines {
			// In parts, so that reads end within lines
			b.instance.Append("line ")
			b.instance.Append(strconv.Itoa(i) + "\n")
			if i%50 == 0 {
				time.Sleep(time.Millisecond)
			}
		}
		wg.Go(func() { _ = m.Delete(context.Background(), "r1") })
		_ = m.Delete(context.Background(), "r1")
		wg.Wait()
	}
}

func TestFollowLogs(t *testing.T) {
	m, s, b, _ := setupLifecycle(t)
	m.followEvery = time.Millisecond
	addStarted(t, s, "r1", StateIdle)

	texts := make(chan string, 100)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- m.FollowLogs(ctx, "r1", func(text string) error { texts <- text; return nil })
	}()

	expect := func(want string) {
		t.Helper()
		select {
		case got := <-texts:
			if got != want {
				t.Fatalf("Expected %q, got %q", want, got)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("Timeout waiting for %q", want)
		}
	}
	expect("")
	b.instance.Append("one\ntw")
	expect("[runner] one\n")
	b.instance.Append("o\n")
	expect("[runner] two\n")

	// More than fits in one read, without the end of a line at first
	b.instance.Append(strings.Repeat("x", maxLogBytes+5))
	reads := b.instance.Reads()
	waitFor(t, func() bool { return b.instance.Reads() > reads+3 })
	b.instance.Append("\nthree\n")
	expect("[runner] (earlier output was cut)\n[runner] three\n")

	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Unexpected error: %v", err)
	}
	reads = b.instance.Reads()
	time.Sleep(20 * time.Millisecond)
	if b.instance.Reads() != reads {
		t.Error("Expected reads to stop with the follower")
	}
}

func TestFollowLogs_HungInstance(t *testing.T) {
	m, s, b, _ := setupLifecycle(t)
	m.followEvery, m.logTimeout = time.Millisecond, time.Minute
	addStarted(t, s, "r1", StateIdle)
	hang := make(chan struct{})
	defer close(hang)
	b.instance.OnRead(func(ctx context.Context) (*types.ExecResult, error) { <-hang; return nil, errors.New("hung") })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.FollowLogs(ctx, "r1", func(string) error { return nil }) }()
	waitFor(t, func() bool { return b.instance.Reads() > 0 })
	cancel()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Expected following to end while the instance hangs")
	}
}

func TestLogsNotFound(t *testing.T) {
	m, s, _, _ := setupLifecycle(t)
	ctx := context.Background()
	if _, err := m.GetLogs(ctx, "unknown"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Expected ErrNotFound, got %v", err)
	}
	if err := m.FollowLogs(ctx, "unknown", func(string) error { t.Error("Unexpected call"); return nil }); !errors.Is(err, ErrNotFound) {
		t.Errorf("Expected ErrNotFound, got %v", err)
	}

	addStored(t, s, "pending", StatePending, 0)
	if logs := getLogs(t, m, "pending"); logs != "" {
		t.Errorf("Expected no logs, got %q", logs)
	}
}

func TestRetentionRemovesLogs(t *testing.T) {
	m, s, b, _ := setupLifecycle(t)
	addStarted(t, s, "r1", StateIdle)
	b.instance.Append("hello\n")
	m.addLog("r1", logLevelSetup, "installed")
	if err := m.Delete(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		age  int
		want error
	}{{6, nil}, {8, ErrNotFound}} {
		if _, err := s.DB().Exec("UPDATE runner_logs SET timestamp = datetime('now', ?)", fmt.Sprintf("-%d days", tt.age)); err != nil {
			t.Fatal(err)
		}
		if err := s.CleanupOldData(context.Background(), 7, 30); err != nil {
			t.Fatal(err)
		}
		if _, err := m.GetLogs(context.Background(), "r1"); !errors.Is(err, tt.want) {
			t.Errorf("After %d days: expected %v, got %v", tt.age, tt.want, err)
		}
	}
}

func TestHasOutput(t *testing.T) {
	instance := sql.NullString{String: "i", Valid: true}
	if hasOutput(nil) || hasOutput(&store.Runner{InstanceID: instance}) {
		t.Error("Expected no output before the runner is registered")
	}
	if !hasOutput(&store.Runner{InstanceID: instance, GitHubRunnerID: sql.NullInt64{Int64: 1, Valid: true}}) {
		t.Error("Expected output once the runner is registered")
	}
}

func TestGiteaStartScript(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	writeScript(t, filepath.Join(dir, "gitea-runner"), `echo "args $*"; cat .runner; umask; echo err >&2; touch started; sleep 5`)
	// Like one that was left behind with other permissions
	if err := os.WriteFile(filepath.Join(dir, ".runner"), []byte("old content that is longer than the new one"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := startScriptIn(dir, log, giteaStartScript)
	cmd := exec.Command("bash", "-c", "umask 022\n"+script)
	cmd.Stdin = strings.NewReader("{\n  \"id\": 42\n}\n")
	start := time.Now()
	if output, err := cmd.CombinedOutput(); err != nil || len(output) != 0 {
		t.Fatalf("Unexpected result: %v, %q", err, output)
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Errorf("Expected the script not to wait for the runner, took %s", elapsed)
	}
	info, err := os.Stat(filepath.Join(dir, ".runner"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("Expected mode 0600, got %v, %v", info, err)
	}
	waitFor(t, func() bool { _, err := os.Stat(filepath.Join(dir, "started")); return err == nil })
	// The runner's own files have the usual permissions
	if data, _ := os.ReadFile(log); string(data) != "args --config arvm.yaml daemon\n{\n  \"id\": 42\n}\n0022\nerr\n" {
		t.Errorf("Unexpected log: %q", data)
	}
}

// A part of a JIT config can come without its start, so its format does not show.
func TestCleanOutput_LongBase64(t *testing.T) {
	part := strings.Repeat("c2VjcmV0", 25)
	stars := strings.Repeat("*", len(part))
	for _, tt := range []struct{ name, text, want string }{
		{"alone", part, stars},
		{"in a text", "a \"" + part + "\", b\n" + part + "==\n", "a \"" + stars + "\", b\n" + stars + "==\n"},
		{"with all characters", "+/-_" + part, "****" + stars},
		{"shorter", part[1:], part[1:]},
		{"line", strings.Repeat("-", 300) + "\n" + strings.Repeat("_x", 300), strings.Repeat("-", 300) + "\n" + strings.Repeat("_x", 300)},
		{"hexadecimal", strings.Repeat("3f78", 100), strings.Repeat("3f78", 100)},
		{"normal error", "failed to run /var/lib/arvm/x at 3f786850e387550fdab836ed7e6dc881de23001b: see https://a.example/x?y=1#z", "failed to run /var/lib/arvm/x at 3f786850e387550fdab836ed7e6dc881de23001b: see https://a.example/x?y=1#z"},
	} {
		if got := cleanOutput(tt.text); got != tt.want {
			t.Errorf("%s: expected %q, got %q", tt.name, tt.want, got)
		}
	}
}

// The start step can reach its limit with the JIT config in its error, also if the
// runner was deleted meanwhile, which makes arvm forget the config.
func TestJITConfigIsNotInLimitLogs(t *testing.T) {
	real := fakeEncodedJITConfig()
	const other = "some-other-format-of-the-config"
	for _, tc := range []struct{ name, config, shown string }{
		{"real", real, real},
		{"other format", other, other},
		{"without its first part", real, real[40:]},
	} {
		for _, deleted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, deleted=%t", tc.name, deleted), func(t *testing.T) {
				testConnection(t, func(t *testing.T, tt *connectionTest) {
					tt.m.limits.install = 100 * time.Millisecond
					tt.answer(types.RemovalDone, nil)
					tt.b.onExec = func(ctx context.Context, script string) error {
						if script != startScript {
							return nil
						}
						if deleted {
							runners, err := tt.s.ListRunners("", "")
							if err != nil || len(runners) != 1 {
								return errTest
							}
							tt.m.jitConfigs.Delete(runners[0].ID)
						}
						<-ctx.Done()
						return errors.New("killed: " + tc.shown)
					}
					id, err := tt.m.CreateRunner(context.Background(), "test-pool", func(context.Context, string) (*types.JITConfig, error) {
						return &types.JITConfig{RunnerID: 42, Encoded: tc.config}, nil
					})
					if err != nil {
						t.Fatal(err)
					}
					tt.m.wg.Wait()
					for where, text := range map[string]string{"log": tt.log.String(), "message": tt.m.Get(id).ErrorMessage} {
						if !strings.Contains(text, "killed: ***") || strings.Contains(text, tc.shown[:24]) || strings.Contains(text, tc.shown[len(tc.shown)-24:]) {
							t.Errorf("Expected the %s to have the error without the JIT config, got %.300s", where, text)
						}
					}
					if !strings.Contains(tt.log.String(), "Stopped a step at its time limit") {
						t.Error("Expected a message about the limit")
					}
				})
			})
		}
	}
}

func TestCleanOutput_Gitea(t *testing.T) {
	const commit = "3f786850e387550fdab836ed7e6dc881de23001b"
	stars := strings.Repeat("*", 40)
	file := giteaFile(42, "r")
	maskedFile := strings.Map(func(r rune) rune {
		if r == '\n' {
			return r
		}
		return '*'
	}, file)
	secrets := []string{file, giteaToken}
	for _, tt := range []struct {
		name, text string
		secrets    []string
		want       string
	}{
		{"token", "a " + giteaToken + " b", secrets, "a " + stars + " b"},
		{"file", "a " + file + " b", secrets, "a " + maskedFile + " b"},
		{"file after a restart", file, nil, strings.Replace(file, giteaToken, stars, 1)},
		{"compact file after a restart", `{"token":"` + giteaToken + `"}`, nil, `{"token":"` + stars + `"}`},
		{"quoted file after a restart", `"{\"token\": \"` + giteaToken + `\"}"`, nil, `"{\"token\": \"` + stars + `\"}"`},
		{"cut token", "a " + giteaToken[:20], secrets, "a " + stars[:20]},
		{"cut token without the closing quote", `"token": "` + giteaToken, nil, `"token": "` + stars},
		{"cut field after a restart", `"token": "` + giteaToken[:3], nil, `"token": "***`},
		{"cut field", `"token": "` + giteaToken[:3], secrets, `"token": "***`},
		{"short value that is not cut", `"token": "abc", "x": 1`, nil, `"token": "abc", "x": 1`},
		{"commit", "HEAD is now at " + commit, secrets, "HEAD is now at " + commit},
		{"commit after a restart", commit, nil, commit},
		{"twice", giteaToken + giteaToken, secrets, stars + stars},
		// Masking the first one must not hide the start of the second
		{"token in a secret that is cut", "x" + giteaToken[:39], []string{"x" + giteaToken[:20], giteaToken}, strings.Repeat("*", 40)},
		{"empty secret", "text", []string{""}, "text"},
		{"empty text", "", secrets, ""},
	} {
		got := cleanOutput(tt.text, tt.secrets...)
		if got != tt.want {
			t.Errorf("%s: expected %q, got %q", tt.name, tt.want, got)
		}
		if len(got) != len(tt.text) {
			t.Errorf("%s: expected the same length", tt.name)
		}
	}
	// Wherever the output ends, the rest of the file has no part of the token
	for n := range file {
		for _, secrets := range [][]string{secrets, nil} {
			got := cleanOutput(file[:n], secrets...)
			if len(got) != n || strings.Contains(got, giteaToken[:1]+giteaToken[1:2]) {
				t.Fatalf("Found a part of the token in %q", got)
			}
		}
	}
}

// Nothing that arvm logs, stores or returns has the credentials of a Gitea runner.
func TestGiteaCredentialsAreNeverShown(t *testing.T) {
	for _, exitCode := range []int{0, 1} {
		t.Run(fmt.Sprintf("exit code %d", exitCode), func(t *testing.T) {
			gt := newGiteaTest(t)
			output := "file " + giteaFile(42, "r") + "token " + giteaToken + "\nnext line\n"
			gt.b.results = map[string]*types.ExecResult{giteaStartScript: {Stderr: output, ExitCode: exitCode}}
			gt.b.instance.SetConsole(output)
			gt.b.instance.Append(output + "cut " + giteaToken[:30])
			id := gt.startGitea(context.Background())
			gt.m.wg.Wait()

			check := func(where, text string) {
				t.Helper()
				if strings.Contains(text, giteaToken[:16]) || strings.Contains(text, giteaToken[24:]) {
					t.Errorf("Found the token in %s: %s", where, text)
				}
			}
			check("the error message", gt.m.Get(id).ErrorMessage)
			check("live logs", getLogs(t, gt.m, id))
			check("the manager", fmt.Sprintf("%v %+v", gt.m, gt.m))
			_ = gt.m.Delete(context.Background(), id)
			logs := getLogs(t, gt.m, id)
			check("saved logs", logs)
			if !strings.Contains(logs, "next line") {
				t.Errorf("Expected the other lines to be kept, got %q", logs)
			}
			check("arvm's log", gt.log.String())
			if _, ok := gt.m.jitConfigs.Load(id); ok {
				t.Error("Expected the credentials to be forgotten")
			}
			var path string
			if err := gt.s.DB().QueryRow("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&path); err != nil {
				t.Fatal(err)
			}
			for _, file := range []string{path, path + "-wal"} {
				data, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(data), giteaToken[:16]) {
					t.Errorf("Found the token in %s", filepath.Base(file))
				}
			}
		})
	}
}

// The runner can be deleted while its start hangs, so its secrets are forgotten.
func TestGiteaCredentialsAreNotInLimitLogs(t *testing.T) {
	testGitea(t, func(t *testing.T, gt *giteaTest) {
		gt.m.limits.install = 100 * time.Millisecond
		gt.b.onExec = func(ctx context.Context, script string) error {
			if script != giteaStartScript {
				return nil
			}
			runners, err := gt.s.ListRunners("", "")
			if err != nil || len(runners) != 1 {
				return errTest
			}
			gt.m.jitConfigs.Delete(runners[0].ID)
			<-ctx.Done()
			return errors.New("killed: " + giteaToken)
		}
		id := gt.startGitea(context.Background())
		gt.m.wg.Wait()
		if message := gt.m.Get(id).ErrorMessage; !strings.Contains(message, "killed: ***") {
			t.Errorf("Expected the masked error, got %q", message)
		}
		if !strings.Contains(gt.log.String(), "Stopped a step at its time limit") {
			t.Error("Expected a message about the limit")
		}
		if strings.Contains(gt.log.String(), giteaToken) || strings.Contains(gt.m.Get(id).ErrorMessage, giteaToken) {
			t.Error("Found the token")
		}
	})
}

// At its limit, a registration is not dropped, since Gitea would keep it.
func TestGitea_RegistrationAtLimit(t *testing.T) {
	testGitea(t, func(t *testing.T, gt *giteaTest) {
		gt.m.limits.install = 50 * time.Millisecond
		registered := make(chan struct{})
		id, err := gt.m.CreateRunner(context.Background(), "test-pool", func(ctx context.Context, name string) (*types.JITConfig, error) {
			defer close(registered)
			<-ctx.Done()
			time.Sleep(50 * time.Millisecond)
			return gt.g.jit(ctx, name)
		})
		if err != nil {
			t.Fatal(err)
		}
		gt.m.wg.Wait()
		<-registered
		gt.want(id, StateFailed, false)
		if gt.g.has(42) || len(gt.b.execs) != 3 {
			t.Error("Expected the runner to be removed from Gitea without being started")
		}
	})
}
