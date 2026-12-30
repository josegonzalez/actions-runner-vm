package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

const giteaBuild = "#!/bin/sh\necho gitea-runner version v6.6.6\n"

func sumOf(content string) string {
	hash, err := hashReader(strings.NewReader(content))
	if err != nil {
		panic(err)
	}
	return hash
}

// hostTest is a manager that keeps runners in a directory, and the server that has them.
type hostTest struct {
	m    *Manager
	dir  string // Of the runners
	logs *syncBuffer
	free uint64

	mu       sync.Mutex
	requests []string
	answer   func(r *http.Request) (*http.Response, error)
}

func (h *hostTest) RoundTrip(r *http.Request) (*http.Response, error) {
	h.mu.Lock()
	h.requests = append(h.requests, r.URL.String())
	h.mu.Unlock()
	resp, err := h.answer(r)
	if resp != nil {
		resp.Request = r
	}
	return resp, err
}

func (h *hostTest) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.requests)
}

func reply(status int, content string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, ContentLength: int64(len(content)), Body: io.NopCloser(strings.NewReader(content))}
}

// serve answers like the servers of both runners.
func serve(r *http.Request) (*http.Response, error) {
	resp := reply(http.StatusNotFound, "")
	switch file := filepath.Base(r.URL.Path); {
	case strings.HasPrefix(file, "actions-runner-linux-x64"):
		resp = reply(http.StatusOK, "an archive\n")
	case strings.HasSuffix(file, "-amd64.sha256"):
		resp = reply(http.StatusOK, sumOf(giteaBuild)+"  "+file+"\n")
	case strings.HasSuffix(file, "-amd64"):
		resp = reply(http.StatusOK, giteaBuild)
	}
	resp.Request = r
	return resp, nil
}

func newHostTest(t *testing.T) *hostTest {
	t.Helper()
	dataDir := t.TempDir()
	h := &hostTest{dir: filepath.Join(dataDir, "runners"), logs: &syncBuffer{}, free: 100 << 30, answer: serve}
	h.m = &Manager{
		ctx: context.Background(), runnerVersion: "9.9.9", giteaRunnerVersion: "6.6.6", now: time.Now,
		log: logging.NewWithOutput("info", h.logs), downloads: newDownloads(dataDir),
		lookUpChecksums: func(context.Context, string) (map[string]string, error) {
			return map[string]string{"x64": sumOf("an archive\n"), "arm64": sumOf("an archive\n")}, nil
		},
	}
	h.m.downloads.client.Transport = h
	h.m.downloads.free = func(string) (uint64, error) { return h.free, nil }
	return h
}

// files returns the names of the files that are kept.
func (h *hostTest) files(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// hostBackend runs the install scripts in a directory that stands in for an instance.
type hostBackend struct {
	types.Backend
	it     *installTest
	remote bool
	steps  []string                      // The last argument of each script
	input  func(r io.Reader) io.Reader   // Changes what an instance receives
	fail   func(step string) (err error) // Fails a command
}

func (b *hostBackend) OnThisHost(context.Context) bool { return !b.remote }

func (b *hostBackend) Exec(ctx context.Context, _ string, cmd []string, stdin io.Reader) (*types.ExecResult, error) {
	step := cmd[len(cmd)-1]
	if step != askStep && step != inputStep {
		step = "download"
	}
	b.steps = append(b.steps, step)
	if b.fail != nil {
		if err := b.fail(step); err != nil {
			return nil, err
		}
	}
	script := strings.NewReplacer("/home/runner", b.it.home, "/root", b.it.root).Replace(cmd[2])
	c := exec.CommandContext(ctx, "bash", append([]string{"-c", script}, cmd[3:]...)...)
	c.Env = []string{"PATH=" + b.it.bin}
	if b.input != nil && stdin != nil {
		stdin = b.input(stdin)
	}
	var out, errOut bytes.Buffer
	c.Stdin, c.Stdout, c.Stderr = stdin, &out, &errOut
	err := c.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return nil, err
	}
	return &types.ExecResult{Stdout: out.String(), Stderr: errOut.String(), ExitCode: c.ProcessState.ExitCode()}, nil
}

func newHostBackend(t *testing.T) *hostBackend {
	t.Helper()
	it := newInstallTest(t)
	if err := os.Mkdir(it.home, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"cat", "sha256sum", "chmod", "mv"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(it.bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	build := filepath.Join(filepath.Dir(it.bin), "build")
	for name, content := range map[string]string{"archive": "an archive\n", "gitea": giteaBuild, "gitea.sha256": sumOf(giteaBuild)} {
		if err := os.WriteFile(build+"-"+name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	it.command(t, "curl", `case "$4" in *.sha256) F=gitea.sha256 ;; *.tar.gz) F=archive ;; *) F=gitea ;; esac; cp "`+build+`-$F" "$3"`)
	// Fails unless the whole archive arrived
	it.command(t, "tar", `read -r CONTENT <"$2" && [ "$CONTENT" = "an archive" ] && cp -R "`+it.download+`/." .`)
	return &hostBackend{it: it}
}

func (h *hostTest) install(t *testing.T, b types.Backend, provider string) (string, error) {
	t.Helper()
	var output strings.Builder
	err := h.m.installRunner(t.Context(), b, "i", h.m.software(provider), config.RootUser, "", false, false, func(text string) { output.WriteString(text) })
	h.m.wg.Wait()
	return output.String(), err
}

func (b *hostBackend) installed(provider string) bool {
	path := "gitea-runner/gitea-runner"
	if provider == config.ProviderGitHub {
		path = "actions-runner/bin/Runner.Listener"
	}
	_, err := os.Stat(filepath.Join(b.it.home, path))
	return err == nil
}

func TestInstallFromHost(t *testing.T) {
	const all = askStep + " " + inputStep
	for _, provider := range []string{config.ProviderGitHub, config.ProviderGitea} {
		requests := map[string]int{config.ProviderGitHub: 1, config.ProviderGitea: 2}[provider]
		for _, tt := range []struct {
			name     string
			change   func(t *testing.T, h *hostTest, b *hostBackend)
			steps    string
			requests int
			log      string
		}{
			{"new", nil, all, requests, "Downloaded the runner"},
			{"remote", func(_ *testing.T, _ *hostTest, b *hostBackend) { b.remote = true }, "download", 0, ""},
			{"no data directory", func(_ *testing.T, h *hostTest, _ *hostBackend) { h.m.downloads = nil }, "download", 0, ""},
			{"other architecture", func(t *testing.T, _ *hostTest, b *hostBackend) { b.it.command(t, "uname", "echo aarch64") }, "", -1, ""},
			{"no space", func(_ *testing.T, h *hostTest, _ *hostBackend) { h.free = 1 << 30 }, askStep + " download", requests, "only 1024 MB are free"},
			{"server fails", func(_ *testing.T, h *hostTest, _ *hostBackend) {
				h.answer = func(r *http.Request) (*http.Response, error) { return nil, errors.New("no route") }
			}, askStep + " download", 1, "no route"},
			{"damaged on the way", func(_ *testing.T, _ *hostTest, b *hostBackend) {
				b.input = func(r io.Reader) io.Reader { return io.MultiReader(r, strings.NewReader("x")) }
			}, all + " download", requests, "The runner did not arrive in an instance"},
			{"cut off", func(_ *testing.T, _ *hostTest, b *hostBackend) {
				b.input = func(r io.Reader) io.Reader { return io.LimitReader(r, 3) }
			}, all + " download", requests, "The runner did not arrive in an instance"},
			{"not saved", func(t *testing.T, _ *hostTest, b *hostBackend) {
				if err := os.Remove(filepath.Join(b.it.bin, "cat")); err != nil {
					t.Fatal(err)
				}
			}, all + " download", requests, "The runner did not arrive in an instance"},
			{"old runner that reads its input", func(t *testing.T, _ *hostTest, b *hostBackend) {
				writeRunner(t, filepath.Join(b.it.home, "actions-runner"), "cat >/dev/null; echo 9.9.8")
				writeScript(t, filepath.Join(b.it.home, "gitea-runner/gitea-runner"), "cat >/dev/null; echo gitea-runner version v6.6.5")
			}, all, requests, ""},
		} {
			t.Run(provider+", "+tt.name, func(t *testing.T) {
				h, b := newHostTest(t), newHostBackend(t)
				if tt.change != nil {
					tt.change(t, h, b)
				}
				output, err := h.install(t, b, provider)
				if err != nil || !b.installed(provider) {
					t.Fatalf("Expected a runner, got %v", err)
				}
				if strings.Contains(output, downloadAnswer) {
					t.Errorf("Expected no answer for arvm in the output, got %q", output)
				}
				if tt.requests >= 0 && (strings.Join(b.steps, " ") != tt.steps || h.count() != tt.requests) {
					t.Errorf("Expected %q and %d requests, got %q and %v", tt.steps, tt.requests, b.steps, h.requests)
				}
				if !strings.Contains(h.logs.String(), tt.log) {
					t.Errorf("Expected %q in the log, got:\n%s", tt.log, h.logs.String())
				}
				if left, err := filepath.Glob(filepath.Join(h.dir, "*"+partSuffix)); err != nil || len(left) != 0 {
					t.Errorf("Expected no temporary file, got %v, %v", left, err)
				}

				// The runner is there now, so nothing is downloaded or sent
				b.steps, h.requests = nil, nil
				output, err = h.install(t, b, provider)
				if err != nil || len(b.steps) != 1 || h.count() != 0 {
					t.Errorf("Expected only one step, got %v, %v and %v", b.steps, h.requests, err)
				}
				if provider == config.ProviderGitHub && !strings.Contains(output, "is already installed") {
					t.Errorf("Expected the output of the script, got %q", output)
				}
			})
		}
	}
}

// The second instance gets the same file, also after a restart, but not one that changed.
func TestInstallFromHost_Again(t *testing.T) {
	h := newHostTest(t)
	name := "actions-runner-linux-x64-9.9.9.tar.gz"
	install := func(steps string, requests int) {
		t.Helper()
		b := newHostBackend(t)
		if _, err := h.install(t, b, config.ProviderGitHub); err != nil || !b.installed(config.ProviderGitHub) {
			t.Fatalf("Expected a runner, got %v", err)
		}
		if strings.Join(b.steps, " ") != steps || h.count() != requests {
			t.Errorf("Expected %q and %d requests, got %q and %v", steps, requests, b.steps, h.requests)
		}
	}
	install("ask input", 1)
	install("ask input", 1)
	if info, err := os.Stat(h.dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("Expected a private directory, got %v, %v", info, err)
	}
	if info, err := os.Stat(filepath.Join(h.dir, name)); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("Expected a private file, got %v, %v", info, err)
	}

	h.m.downloads.files = map[string]*download{}
	install("ask input", 1)
	if err := os.WriteFile(filepath.Join(h.dir, name), []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	install("ask input download", 1) // Each instance checks the file
	if !strings.Contains(h.logs.String(), "it has a wrong checksum: expected "+sumOf("an archive\n")+", got "+sumOf("changed")) {
		t.Errorf("Expected the reason, got:\n%s", h.logs.String())
	}
	install("ask download", 1)
	start := time.Now()
	h.m.now = func() time.Time { return start.Add(2 * downloadRetry) }
	install("ask input", 2)
	if err := os.Remove(filepath.Join(h.dir, name)); err != nil {
		t.Fatal(err)
	}
	install("ask download", 2)
	h.m.now = func() time.Time { return start.Add(4 * downloadRetry) }
	install("ask input", 3)
}

// With an empty input, the install script could wait forever.
func TestInstallFromHost_Emptied(t *testing.T) {
	h := newHostTest(t)
	install := func(steps string, requests int) {
		t.Helper()
		b := newHostBackend(t)
		if _, err := h.install(t, b, config.ProviderGitHub); err != nil || !b.installed(config.ProviderGitHub) {
			t.Fatalf("Expected a runner, got %v", err)
		}
		if strings.Join(b.steps, " ") != steps || h.count() != requests {
			t.Errorf("Expected %q and %d requests, got %q and %v", steps, requests, b.steps, h.requests)
		}
	}
	install("ask input", 1)
	if err := os.Truncate(filepath.Join(h.dir, h.m.software(config.ProviderGitHub).file("x64")), 0); err != nil {
		t.Fatal(err)
	}
	install("ask download", 1)
	if !strings.Contains(h.logs.String(), "it is empty") {
		t.Errorf("Expected the reason, got:\n%s", h.logs.String())
	}
	install("ask download", 1)
	start := time.Now()
	h.m.now = func() time.Time { return start.Add(2 * downloadRetry) }
	install("ask input", 2)
}

// The instance must get an input and then notice that the file is not complete.
func TestInstallFromHost_EmptiedMeanwhile(t *testing.T) {
	h, b := newHostTest(t), newHostBackend(t)
	archive := "an archive\n" + strings.Repeat("x", 1<<20)
	h.answer = func(*http.Request) (*http.Response, error) { return reply(http.StatusOK, archive), nil }
	h.m.lookUpChecksums = func(context.Context, string) (map[string]string, error) {
		return map[string]string{"x64": sumOf(archive)}, nil
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(b.it.bin), "build-archive"), []byte(archive), 0o600); err != nil {
		t.Fatal(err)
	}
	b.input = func(r io.Reader) io.Reader {
		if err := os.Truncate(filepath.Join(h.dir, h.m.software(config.ProviderGitHub).file("x64")), 0); err != nil {
			t.Fatal(err)
		}
		received, err := io.ReadAll(r)
		if err != nil || len(received) == 0 || len(received) == len(archive) {
			t.Errorf("Expected a part of the runner, got %d bytes, %v", len(received), err)
		}
		return bytes.NewReader(received)
	}
	if _, err := h.install(t, b, config.ProviderGitHub); err != nil || !b.installed(config.ProviderGitHub) {
		t.Fatalf("Expected a runner, got %v", err)
	}
	if got := strings.Join(b.steps, " "); got != "ask input download" {
		t.Errorf("Expected the instance to download the runner, got %q", got)
	}
	if !strings.Contains(h.logs.String(), "it has a wrong checksum: expected "+sumOf(archive)+", got "+sumOf("")) {
		t.Errorf("Expected the reason, got:\n%s", h.logs.String())
	}
}

// An instance must not choose what is downloaded.
func TestInstallFromHost_WrongAnswer(t *testing.T) {
	h := newHostTest(t)
	b := &answerBackend{answer: downloadAnswer + "../../other\n"}
	if _, err := h.install(t, b, config.ProviderGitea); err != nil || h.count() != 0 || b.count != 2 {
		t.Errorf("Expected the instance to download the runner, got %v and %v", h.requests, err)
	}
}

// answerBackend gives each script the same answer.
type answerBackend struct {
	types.Backend
	answer string
	count  int
}

func (b *answerBackend) OnThisHost(context.Context) bool { return true }

func (b *answerBackend) Exec(context.Context, string, []string, io.Reader) (*types.ExecResult, error) {
	b.count++
	return &types.ExecResult{Stdout: b.answer}, nil
}

func TestInstallFromHost_Errors(t *testing.T) {
	for step, steps := range map[string]int{askStep: 1, inputStep: 2} {
		h, b := newHostTest(t), newHostBackend(t)
		b.fail = func(s string) error {
			if s == step {
				return errors.New("no connection")
			}
			return nil
		}
		if _, err := h.install(t, b, config.ProviderGitHub); err == nil || !strings.Contains(err.Error(), "no connection") || len(b.steps) != steps {
			t.Errorf("Expected the error of %s, got %v after %v", step, err, b.steps)
		}
	}
	// What the runner itself needs does not get better with another download
	h, b := newHostTest(t), newHostBackend(t)
	writeRunner(t, b.it.download, "exit 1")
	if _, err := h.install(t, b, config.ProviderGitHub); err == nil || !slices.Equal(b.steps, []string{askStep, inputStep}) {
		t.Errorf("Expected an error of the runner, got %v after %v", err, b.steps)
	}
}

// Without a checksum that is known, arvm keeps no file.
func TestInstallFromHost_NoChecksum(t *testing.T) {
	for name, sums := range map[string]map[string]string{
		"nothing": nil, "not for this build": {"x64": "", "arm64": sumOf("x")}, "contradiction": {"x64": sumOf("an archive\n") + "," + sumOf("x")},
	} {
		h, b := newHostTest(t), newHostBackend(t)
		h.m.lookUpChecksums = func(context.Context, string) (map[string]string, error) { return sums, nil }
		_, err := h.install(t, b, config.ProviderGitHub)
		if (err != nil) != (name == "contradiction") || h.count() != 0 || b.steps[len(b.steps)-1] != "download" || (len(b.steps) == 1) != (name == "nothing") {
			t.Errorf("%s: expected the instance to download the runner, got %v, %v and %v", name, b.steps, h.requests, err)
		}
	}
}

func (h *hostTest) hostFile(ctx context.Context) (string, error) {
	return h.m.hostFile(ctx, h.m.software(config.ProviderGitHub), "x64", sumOf("an archive\n"))
}

// All runners share a download, which goes on if the first one is deleted.
func TestHostFile_Shared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHostTest(t)
		h.answer = func(r *http.Request) (*http.Response, error) {
			select {
			case <-time.After(30 * time.Second):
				return serve(r)
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		first, cancel := context.WithCancel(t.Context())
		results := make(chan string, 5)
		for i := range 5 {
			ctx := t.Context()
			if i == 0 {
				ctx = first
			}
			go func() {
				sum, err := h.hostFile(ctx)
				results <- fmt.Sprint(sum, err)
			}()
			synctest.Wait()
		}
		cancel()
		if got := <-results; got != fmt.Sprint("", context.Canceled) {
			t.Errorf("Expected the first one to end, got %s", got)
		}
		for range 4 {
			if got := <-results; got != fmt.Sprint(sumOf("an archive\n"), nil) {
				t.Errorf("Expected the file, got %s", got)
			}
		}
		if h.count() != 1 {
			t.Errorf("Expected one download, got %v", h.requests)
		}
	})
}

func TestHostFile_Retry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHostTest(t)
		h.answer = func(r *http.Request) (*http.Response, error) { return reply(http.StatusBadGateway, ""), nil }
		want := func(sum string, requests, warnings int) {
			t.Helper()
			got, err := h.hostFile(t.Context())
			if err != nil || got != sum || h.count() != requests {
				t.Errorf("Expected %q after %d requests, got %q after %d, %v", sum, requests, got, h.count(), err)
			}
			if n := strings.Count(h.logs.String(), "github.com answered with status 502"); n != warnings {
				t.Errorf("Expected %d warnings, got:\n%s", warnings, h.logs.String())
			}
		}
		want("", 1, 1)
		time.Sleep(downloadRetry - time.Second)
		want("", 1, 1)
		time.Sleep(time.Second)
		want("", 2, 1)
		h.answer = serve
		time.Sleep(downloadRetry)
		want(sumOf("an archive\n"), 3, 1)

		// A failure after that is a new one
		name := h.m.software(config.ProviderGitHub).file("x64")
		h.m.dropDownload(name, errors.New("test"))
		if err := os.Remove(filepath.Join(h.dir, name)); err != nil {
			t.Fatal(err)
		}
		h.answer = func(r *http.Request) (*http.Response, error) { return reply(http.StatusBadGateway, ""), nil }
		time.Sleep(downloadRetry)
		want("", 4, 2)
	})
}

// steadyBody sends a byte per interval until its end.
type steadyBody struct {
	ctx      context.Context
	left     int
	interval time.Duration
}

func (b *steadyBody) Read(p []byte) (int, error) {
	if b.left == 0 {
		return 0, io.EOF
	}
	n, err := (&slowBody{b.ctx, 1, b.interval}).Read(p)
	b.left -= n
	return n, err
}

func (b *steadyBody) Close() error { return nil }

// On a slow connection, a download can take longer than a runner may wait. The next runner
// finds it nevertheless.
func TestHostFile_SlowConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHostTest(t)
		h.answer = func(r *http.Request) (*http.Response, error) {
			resp := reply(http.StatusOK, "")
			resp.Body, resp.ContentLength = &steadyBody{r.Context(), 48, 50 * time.Second}, 48 // 40 minutes
			return resp, nil
		}
		sw, sum := h.m.software(config.ProviderGitHub), sumOf(strings.Repeat("x", 48))
		start := time.Now()
		first, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
		defer cancel()
		if got, err := h.m.hostFile(first, sw, "x64", sum); got != "" || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Expected the first runner to reach its limit, got %q, %v", got, err)
		}
		second, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
		defer cancel()
		if got, err := h.m.hostFile(second, sw, "x64", sum); got != sum || err != nil {
			t.Errorf("Expected the file, got %q, %v", got, err)
		}
		if took := time.Since(start); took != 40*time.Minute || h.count() != 1 || strings.Contains(h.logs.String(), `"warn"`) {
			t.Errorf("Expected one download of 40 minutes, took %s with %v and:\n%s", took, h.requests, h.logs.String())
		}
	})
}

// A manager that stops ends a download, waits for that, and does not warn about it.
func TestHostFile_Shutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHostTest(t)
		ctx, stop := context.WithCancel(t.Context())
		h.m.ctx = ctx
		h.answer = func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			time.Sleep(time.Second)
			return nil, r.Context().Err()
		}
		runner, cancel := context.WithCancel(t.Context())
		go func() { _, _ = h.hostFile(runner) }()
		synctest.Wait()
		cancel()
		stop()
		start := time.Now()
		h.m.wg.Wait()
		if took := time.Since(start); took != time.Second {
			t.Errorf("Expected to wait for the end of the download, took %s", took)
		}
		if strings.Contains(h.logs.String(), `"warn"`) {
			t.Errorf("Expected no warning, got:\n%s", h.logs.String())
		}
	})
}

// Something else in place of the file counts as missing. Opening a pipe would wait for a
// writer.
func TestInstallFromHost_NoRegularFile(t *testing.T) {
	const content = "an archive\n"
	for name, put := range map[string]func(path string) error{
		"pipe": func(path string) error { return syscall.Mkfifo(path, 0o600) },
		"link": func(path string) error {
			return errors.Join(os.WriteFile(path+".other", []byte(content), 0o600), os.Symlink(path+".other", path))
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, b := newHostTest(t), newHostBackend(t)
			path := filepath.Join(h.dir, h.m.software(config.ProviderGitHub).file("x64"))
			if err := errors.Join(os.Mkdir(h.dir, 0o700), put(path)); err != nil {
				t.Fatal(err)
			}
			if _, err := h.install(t, b, config.ProviderGitHub); err != nil || !slices.Equal(b.steps, []string{askStep, inputStep}) || h.count() != 1 {
				t.Errorf("Expected a new download, got %v, %v and %v", b.steps, h.requests, err)
			}
			// It appears after the check of the file
			if err := errors.Join(os.Remove(path), os.RemoveAll(path+".other"), put(path)); err != nil {
				t.Fatal(err)
			}
			b = newHostBackend(t)
			if _, err := h.install(t, b, config.ProviderGitHub); err != nil || !slices.Equal(b.steps, []string{askStep, "download"}) {
				t.Errorf("Expected the instance to download the runner, got %v and %v", b.steps, err)
			}
			if !strings.Contains(h.logs.String(), "cannot be used") {
				t.Errorf("Expected a warning, got:\n%s", h.logs.String())
			}
		})
	}
}

// A problem of one instance changes nothing for the others.
func TestInstallFromHost_OnlyOneInstance(t *testing.T) {
	for _, provider := range []string{config.ProviderGitHub, config.ProviderGitea} {
		for name, damage := range map[string]func(b *hostBackend){
			"damaged on the way": func(b *hostBackend) {
				b.input = func(r io.Reader) io.Reader { return io.MultiReader(r, strings.NewReader("x")) }
			},
			"full disk": func(b *hostBackend) { b.it.command(t, "cat", "echo 'No space left on device' >&2; exit 1") },
		} {
			h, b := newHostTest(t), newHostBackend(t)
			if name == "full disk" {
				if err := os.Remove(filepath.Join(b.it.bin, "cat")); err != nil {
					t.Fatal(err)
				}
			}
			damage(b)
			if _, err := h.install(t, b, provider); err != nil || !slices.Equal(b.steps, []string{askStep, inputStep, "download"}) {
				t.Errorf("%s: expected the instance to download the runner, got %v and %v", name, b.steps, err)
			}
			requests := h.count()
			other := newHostBackend(t)
			if _, err := h.install(t, other, provider); err != nil || !slices.Equal(other.steps, []string{askStep, inputStep}) || h.count() != requests {
				t.Errorf("%s: expected the next one to get the file, got %v, %v and %v", name, other.steps, h.requests, err)
			}
			log := h.logs.String()
			if strings.Count(log, `"warn"`) != 1 || !strings.Contains(log, `"instance":"i"`) || name == "full disk" && !strings.Contains(log, "No space left") {
				t.Errorf("%s: expected one warning about the instance, got:\n%s", name, log)
			}
		}
	}
}

// A redirect can lead to an address that has a signature or a password.
func TestDownloads_NoAddressInErrors(t *testing.T) {
	for name, tc := range map[string]struct{ to, want string }{
		"no answer":       {"https://bob:s3cret@files.example.com/x?sig=s3cret", "files.example.com"},
		"HTTP":            {"http://bob:s3cret@files.example.com/x?sig=s3cret", "unexpected redirect"},
		"invalid address": {"https://files.example.com:s3cret/x?sig=s3cret", "invalid address"},
		"many":            {"https://example.com/file?sig=s3cret", "unexpected redirect"},
	} {
		h := newHostTest(t)
		h.answer = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host != "example.com" {
				return nil, errors.New("no route")
			}
			resp := reply(http.StatusFound, "")
			resp.Header.Set("Location", tc.to)
			return resp, nil
		}
		_, _, err := h.m.downloads.get(t.Context(), "https://example.com/file", "file", sumOf("x"))
		if err == nil || strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "bob") || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: expected an error with %q and without the address, got %v", name, tc.want, err)
		}
		if name == "many" && h.count() != 10 {
			t.Errorf("Expected 10 requests, got %d", h.count())
		}
	}
}

// slowBody sends a byte per interval, and then nothing more.
type slowBody struct {
	ctx      context.Context
	bytes    int
	interval time.Duration
}

func (b *slowBody) Read(p []byte) (int, error) {
	wait := time.After(b.interval)
	if b.bytes == 0 {
		wait = nil
	}
	select {
	case <-wait:
		b.bytes--
		p[0] = 'x'
		return 1, nil
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	}
}

func (b *slowBody) Close() error { return nil }

func TestDownloads_Fail(t *testing.T) {
	const url = "https://example.com/file"
	sum := sumOf("an archive\n")
	for _, tt := range []struct {
		name   string
		answer func(r *http.Request) (*http.Response, error)
		free   uint64
		want   string
		took   time.Duration
	}{
		{"wrong checksum", func(*http.Request) (*http.Response, error) { return reply(200, "x"), nil }, 2 << 30, "expected " + sum + ", got " + sumOf("x"), 0},
		{"status", func(*http.Request) (*http.Response, error) { return reply(404, "an archive\n"), nil }, 2 << 30, "example.com answered with status 404", 0},
		{"HTTP", func(r *http.Request) (*http.Response, error) {
			resp := reply(302, "")
			resp.Header.Set("Location", "http://example.com/other")
			if r.URL.Scheme == "http" {
				resp = reply(200, "an archive\n")
			}
			resp.Request = r
			return resp, nil
		}, 2 << 30, "unexpected redirect", 0},
		{"no space for the size", func(*http.Request) (*http.Response, error) { return reply(200, "an archive\n"), nil }, 1<<30 + 10, "are free in", 0},
		{"no space without a size", func(*http.Request) (*http.Response, error) {
			resp := reply(200, "an archive\n")
			resp.ContentLength = -1
			return resp, nil
		}, 2<<30 - 1, "are free in", 0},
		{"stops", func(r *http.Request) (*http.Response, error) {
			resp := reply(200, "")
			resp.Body = &slowBody{r.Context(), 3, 50 * time.Second}
			return resp, nil
		}, 2 << 30, "nothing arrived for 1m0s", 150*time.Second + downloadStall},
		{"no answer", func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}, 2 << 30, "nothing arrived for 1m0s", downloadStall},
		{"too slow", func(r *http.Request) (*http.Response, error) {
			resp := reply(200, "")
			resp.Body = &slowBody{r.Context(), 1000, 50 * time.Second}
			return resp, nil
		}, 2 << 30, "deadline exceeded", downloadLimit},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHostTest(t)
				h.answer, h.free = tt.answer, tt.free
				start := time.Now()
				got, _, err := h.m.downloads.get(t.Context(), url, "file", sum)
				if got != "" || err == nil || !strings.Contains(err.Error(), tt.want) || time.Since(start) != tt.took {
					t.Errorf("Expected %q after %s, got %q, %v after %s", tt.want, tt.took, got, err, time.Since(start))
				}
				if files := h.files(t); len(files) != 0 {
					t.Errorf("Expected no file, got %v", files)
				}
			})
		})
	}
}

// arvm does not create the data directory, and does not repeat that it is missing.
func TestCleanDownloads_NoDataDirectory(t *testing.T) {
	h, b := newHostTest(t), newHostBackend(t)
	if err := os.Remove(filepath.Dir(h.dir)); err != nil {
		t.Fatal(err)
	}
	h.m.cleanDownloads()
	h.m.cleanDownloads()
	if _, err := h.install(t, b, config.ProviderGitHub); err != nil || !slices.Equal(b.steps, []string{"download"}) {
		t.Errorf("Expected the instance to download the runner, got %v, %v", b.steps, err)
	}
	if strings.Count(h.logs.String(), "\n") != 1 || !strings.Contains(h.logs.String(), "does not exist") {
		t.Errorf("Expected one line, got:\n%s", h.logs.String())
	}
}

func TestCleanDownloads(t *testing.T) {
	h := newHostTest(t)
	h.m.cleanDownloads() // Without the directory
	if err := os.MkdirAll(filepath.Join(h.dir, "actions-runner-linux-dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	keep := []string{
		"actions-runner-linux-arm64-9.9.9.tar.gz", "actions-runner-linux-dir", "actions-runner-linux-x64-9.9.9.tar.gz",
		"gitea-runner-6.6.6-linux-amd64", "gitea-runner-6.6.6-linux-arm-7", "notes.txt",
	}
	for _, name := range append([]string{
		"actions-runner-linux-x64-9.9.8.tar.gz", "actions-runner-linux-x64-9.9.9.tar.gz.123.part",
		"gitea-runner-6.6.5-linux-amd64", "gitea-runner-6.6.6-linux-amd64.123.part",
	}, keep...) {
		if name != "actions-runner-linux-dir" {
			if err := os.WriteFile(filepath.Join(h.dir, name), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	s, err := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	m := NewManager(s, &fakeBackend{}, Providers{}, pool.NewManager(nil, s, h.m.log), Options{RunnerVersion: "9.9.9", GiteaRunnerVersion: "6.6.6", DataDir: filepath.Dir(h.dir)}, h.m.log)
	ctx, cancel := context.WithCancel(t.Context())
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	m.Stop()
	if files := h.files(t); !slices.Equal(files, keep) || strings.Contains(h.logs.String(), `"warn"`) {
		t.Errorf("Expected %v, got %v and:\n%s", keep, files, h.logs.String())
	}
}

// The host asks for the same files as the scripts.
func TestSoftware_URL(t *testing.T) {
	h := newHostTest(t)
	for provider, want := range map[string]string{
		config.ProviderGitHub: "https://github.com/actions/runner/releases/download/v9.9.9/actions-runner-linux-x64-9.9.9.tar.gz",
		config.ProviderGitea:  "https://dl.gitea.com/gitea-runner/6.6.6/gitea-runner-6.6.6-linux-x64",
	} {
		sw := h.m.software(provider)
		if got := sw.url("x64"); got != want {
			t.Errorf("Expected %s, got %s", want, got)
		}
		script := strings.NewReplacer("${RUNNER_VERSION}", sw.version, "${RUNNER_ARCH}", "x64",
			"${RUNNER_TARBALL}", "actions-runner-linux-x64-9.9.9.tar.gz").Replace(sw.install)
		if !strings.Contains(script, `RUNNER_URL="`+want+`"`) {
			t.Errorf("Expected the script to download %s", want)
		}
		for _, arch := range sw.archs {
			if !strings.Contains(sw.install, "RUNNER_ARCH="+arch+" ;;") {
				t.Errorf("Expected the script to know %s", arch)
			}
		}
	}
	for want, constant := range map[string]string{
		`"$5" = ` + askStep: askStep, `"$5" = ` + inputStep: inputStep, `echo "` + downloadAnswer: "answer", fmt.Sprintf("exit %d", notReceived): "exit code", fmt.Sprintf("|| exit %d", notStored): "other exit code",
	} {
		if !strings.Contains(installScript, want) || !strings.Contains(giteaInstallScript, want) {
			t.Errorf("Expected both scripts to know the %s", constant)
		}
	}
}
