package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/orbstack"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

const testMirror = "http://192.0.2.10:5000"

// mirrorBackend is an instance with the configuration of Docker and a daemon.
type mirrorBackend struct {
	types.Backend
	docker, running bool
	starting        int      // How often docker info fails, always if negative
	file            string   // daemon.json
	mirrors         []string // Of the daemon
	ignores         bool     // The daemon does not take over a mirror
	readOnly        bool
	calls           []string
}

func (b *mirrorBackend) Type() types.BackendType { return types.BackendFirecracker }

func (b *mirrorBackend) reload() {
	var settings struct {
		Mirrors []string `json:"registry-mirrors"`
	}
	if json.Unmarshal([]byte(b.file), &settings) == nil && !b.ignores {
		b.mirrors = nil
		for _, mirror := range settings.Mirrors {
			b.mirrors = append(b.mirrors, strings.TrimSuffix(mirror, "/")+"/")
		}
	}
}

func (b *mirrorBackend) Exec(ctx context.Context, id string, cmd []string, stdin io.Reader) (*types.ExecResult, error) {
	call, result := "", &types.ExecResult{}
	switch {
	case slices.Equal(cmd, []string{"docker", "info"}):
		call = "docker info"
		if b.starting != 0 {
			b.starting--
			result.ExitCode = 1
		}
	case cmd[2] == readDockerConfigScript:
		call, result.Stdout = "read", "none\n"+b.file
		if b.docker {
			result.Stdout = "docker\n" + b.file
		}
	case cmd[2] == writeDockerConfigScript:
		call = "write"
		if b.readOnly {
			result = &types.ExecResult{ExitCode: 1, Stderr: "Read-only file system\n"}
			break
		}
		content, _ := io.ReadAll(stdin)
		b.file = string(content)
	case cmd[2] == dockerInstallScript:
		call = "install Docker"
		if !b.docker {
			b.docker, b.running = true, true
			b.reload()
		}
	case cmd[2] == findDockerdScript && len(cmd) == 3:
		call = "find"
		if b.running {
			result.Stdout = "42\n"
		}
	case cmd[2] == findDockerdScript:
		call = "reload"
		b.reload()
	case cmd[2] == dockerMirrorsScript:
		call = "mirrors"
		out, _ := json.Marshal(b.mirrors)
		result.Stdout = string(out) + "\n"
	case cmd[2] == installScript:
		call = "install"
	}
	b.calls = append(b.calls, call)
	return result, nil
}

func TestDockerMirror(t *testing.T) {
	const slashed = testMirror + "/"
	proxies := `{"proxies":{"http-proxy":"http://u:secret@proxy"},`
	for name, tc := range map[string]struct {
		b              mirrorBackend
		nested, strict bool
		want           []string // Calls
		log, err       string
	}{
		"installs Docker": {
			nested: true,
			want:   []string{"read", "write", "install Docker", "find", "docker info", "mirrors", "install"},
		},
		"Docker runs": {
			b:    mirrorBackend{docker: true, running: true},
			want: []string{"read", "write", "find", "docker info", "mirrors", "reload", "mirrors", "install"},
		},
		"Docker runs with another mirror": {
			b:    mirrorBackend{docker: true, running: true, mirrors: []string{slashed, "https://old/"}},
			want: []string{"read", "write", "find", "docker info", "mirrors", "reload", "mirrors", "install"},
		},
		"Docker uses the mirror": {
			b:    mirrorBackend{docker: true, running: true, mirrors: []string{slashed}},
			want: []string{"read", "write", "find", "docker info", "mirrors", "install"},
		},
		"Docker uses the mirror without a slash": {
			b:    mirrorBackend{docker: true, running: true, mirrors: []string{testMirror}},
			want: []string{"read", "write", "find", "docker info", "mirrors", "install"},
		},
		"Docker does not run": {
			b:    mirrorBackend{docker: true},
			want: []string{"read", "write", "find", "install"},
		},
		"Docker starts": {
			b:    mirrorBackend{docker: true, running: true, starting: 2},
			want: []string{"read", "write", "find", "docker info", "docker info", "docker info", "mirrors", "reload", "mirrors", "install"},
		},
		"Docker never starts": {
			b:    mirrorBackend{docker: true, running: true, starting: -1},
			want: []string{"read", "write", "find", "docker info"},
			err:  "docker did not start within 3s",
		},
		"no Docker": {
			want: []string{"read", "install"},
			log:  noDockerText,
		},
		"mirror is ignored": {
			b:    mirrorBackend{docker: true, running: true, ignores: true},
			want: []string{"read", "write", "find", "docker info", "mirrors", "reload", "mirrors", "install"},
			log:  noMirrorText,
		},
		"mirror is ignored in a base": {
			b:      mirrorBackend{docker: true, running: true, ignores: true},
			strict: true,
			want:   []string{"read", "write", "find", "docker info", "mirrors", "reload", "mirrors"},
			err:    "docker does not use the registry mirror",
		},
		"invalid configuration": {
			b:    mirrorBackend{docker: true, file: proxies + "}"},
			want: []string{"read"},
			err:  "/etc/docker/daemon.json of the instance is not a valid JSON object",
		},
		"cannot write": {
			b:    mirrorBackend{docker: true, readOnly: true},
			want: []string{"read", "write"},
			err:  "failed to write /etc/docker/daemon.json: exit code 1: Read-only file system",
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, b, log := &Manager{}, tc.b, ""
				m.bases = &bases{m: m, limits: baseLimits{docker: 3 * time.Second, reload: 3 * time.Second, poll: time.Second}}
				err := m.installRunner(t.Context(), &b, "i", software{install: installScript}, config.RootUser, testMirror, tc.nested, tc.strict, func(s string) { log += s })
				// Not the repeated ones, whose number is a matter of the time limits
				calls := b.calls
				if tc.b.ignores || tc.b.starting < 0 {
					calls = slices.Compact(calls)
				}
				if !slices.Equal(calls, tc.want) {
					t.Errorf("Expected %q, got %q", tc.want, calls)
				}
				if log != tc.log {
					t.Errorf("Expected the log %q, got %q", tc.log, log)
				}
				if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
					t.Errorf("Expected the error %q, got %v", tc.err, err)
				}
				if err != nil && (strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "192.0.2.10")) {
					t.Errorf("Expected neither the configuration nor the mirror in the error, got %v", err)
				}
			})
		})
	}
}

func TestDockerMirror_NotSet(t *testing.T) {
	m, b := &Manager{}, mirrorBackend{docker: true, running: true}
	if err := m.installRunner(t.Context(), &b, "i", software{install: installScript}, config.RootUser, "", true, false, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"install Docker", "install"}; !slices.Equal(b.calls, want) {
		t.Errorf("Expected %q, got %q", want, b.calls)
	}
}

// The time limit of the pool ends each wait, and is the reason that the runner fails.
func TestDockerMirror_RunnerLimit(t *testing.T) {
	for name, b := range map[string]mirrorBackend{
		"Docker starts":     {docker: true, running: true, starting: -1},
		"mirror is ignored": {docker: true, running: true, ignores: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := &Manager{}
				m.bases = &bases{m: m, limits: baseLimits{docker: time.Minute, reload: time.Minute, poll: time.Second}}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				start := time.Now()
				if err := m.applyDockerMirror(ctx, &b, "i", testMirror, false, func(string) {}); !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("Expected the limit of the runner, got %v", err)
				}
				wantTook(t, start, 5*time.Second)
			})
		})
	}
}

func TestWithMirror(t *testing.T) {
	const mirrors = `"registry-mirrors":["` + testMirror + `"]`
	for current, want := range map[string]string{
		"":                       "{" + mirrors + "}",
		" \n":                    "{" + mirrors + "}",
		"\ufeff{}":               "{" + mirrors + "}",
		`{"registry-mirrors":1}`: "{" + mirrors + "}",
		`{"features":{"x":true},"max-concurrent-downloads":12345678901234567890,"registry-mirrors":["https://old"]}`: `{"features":{"x":true},"max-concurrent-downloads":12345678901234567890,` + mirrors + "}",
		"{broken": "", "[]": "", "null": "", `"x"`: "", "{} {}": "",
	} {
		got, err := withMirror([]byte(current), testMirror)
		compact := strings.NewReplacer(" ", "", "\n", "").Replace(string(got))
		if compact != want || (err == nil) != (want != "") {
			t.Errorf("Expected %q for %q, got %q, %v", want, current, compact, err)
		}
	}
}

func TestDockerConfigScripts(t *testing.T) {
	dir := t.TempDir()
	run := func(script, stdin string) string {
		t.Helper()
		cmd := exec.Command("bash", "-c", strings.ReplaceAll(script, "/etc/docker", filepath.Join(dir, "docker")))
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		_, rest, _ := strings.Cut(string(out), "\n")
		return rest
	}
	if got := run(readDockerConfigScript, ""); got != "" {
		t.Errorf("Expected no configuration, got %q", got)
	}
	run(writeDockerConfigScript, "{\n}")
	if got := run(readDockerConfigScript, ""); got != "{\n}\n" {
		t.Errorf("Expected what was written, got %q", got)
	}

	// A link and the mode of its target stay
	path, target := filepath.Join(dir, "docker", "daemon.json"), filepath.Join(dir, "target")
	writeFile(t, target, "{}")
	if err := errors.Join(os.Remove(path), os.Symlink(target, path)); err != nil {
		t.Fatal(err)
	}
	run(writeDockerConfigScript, `{"a":1}`)
	content, err := os.ReadFile(target)
	if err != nil || string(content) != `{"a":1}`+"\n" {
		t.Errorf("Expected the target to be written, got %q, %v", content, err)
	}
	if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("Expected the mode to stay, got %v, %v", info, err)
	}

	cmd := exec.Command("bash", "-c", strings.ReplaceAll(writeDockerConfigScript, "/etc/docker", filepath.Join(dir, "docker")))
	if err := cmd.Run(); err == nil {
		t.Error("Expected an error without content")
	}
	if content, _ := os.ReadFile(target); len(content) == 0 {
		t.Error("Expected the file to keep its content")
	}
}

// The first line says whether there is Docker, also if there is only its daemon.
func TestReadDockerConfigScript(t *testing.T) {
	for command, want := range map[string]string{"docker": "docker\n", "dockerd": "docker\n", "podman": "none\n"} {
		bin := t.TempDir()
		writeScript(t, filepath.Join(bin, command), "")
		cmd := exec.Command("bash", "-c", strings.ReplaceAll(readDockerConfigScript, "/etc/docker", bin))
		cmd.Env = []string{"PATH=" + bin}
		if out, err := cmd.Output(); err != nil || string(out) != want {
			t.Errorf("Expected %q with %s, got %q, %v", want, command, out, err)
		}
	}
}

// A slash at the end of the setting makes no difference, since Docker adds one itself.
func TestUsesMirror_Slash(t *testing.T) {
	for _, mirror := range []string{testMirror, testMirror + "/"} {
		b := mirrorBackend{docker: true, running: true, mirrors: []string{testMirror + "/"}}
		if !usesMirror(t.Context(), &b, "i", mirror) {
			t.Errorf("Expected Docker to use %s", mirror)
		}
	}
}

func TestFindDockerdScript(t *testing.T) {
	proc := t.TempDir()
	process := func(id, command, namespace string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(proc, id, "ns"), 0o755); err != nil {
			t.Fatal(err)
		}
		if command != "" {
			writeFile(t, filepath.Join(proc, id, "comm"), command+"\n")
		}
		if err := os.Symlink("pid:["+namespace+"]", filepath.Join(proc, id, "ns", "pid")); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) string {
		t.Helper()
		script := "kill() { echo \"kill $*\"; }\n" + strings.ReplaceAll(findDockerdScript, "/proc", proc)
		cmd := exec.Command("bash", append([]string{"-c", script, "docker"}, args...)...)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil || stderr.Len() > 0 {
			t.Fatalf("Unexpected error %v: %s", err, stderr.String())
		}
		return string(out)
	}
	process("self", "bash", "1")
	process("1", "systemd", "1")
	process("20", "", "1") // Has ended
	process("30", "dockerd", "2")
	process("40", "dockerd-rootless", "1")
	for _, arg := range []string{"", "reload"} {
		if got := run(arg); got != "" {
			t.Errorf("Expected no daemon, got %q", got)
		}
	}
	process("50", "dockerd", "1")
	process("60", "dockerd", "1")
	if got := run(); got != "50\n" {
		t.Errorf("Expected the daemon and no signal, got %q", got)
	}
	if got := run("reload"); got != "50\nkill -HUP 50\n" {
		t.Errorf("Expected one signal, got %q", got)
	}
}

func TestDockerMirror_Hash(t *testing.T) {
	b, err := orbstack.New(config.BackendConfig{Name: "b1"}, logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	s := &bases{m: &Manager{runnerVersion: "1.0.0"}}
	hash := func(mirror string) string {
		t.Helper()
		h, err := s.hash(b, baseSpec{types.InstanceSpec{Image: "ubuntu:24.04", Nested: true, User: config.RootUser, DockerMirror: mirror}, config.ProviderGitHub})
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	// The hash from before there were mirrors, so that bases are kept
	none, first, second := hash(""), hash(testMirror), hash("https://m.example.com")
	if none != "0a2d43a26e68" || first == none || second == none || first == second {
		t.Errorf("Expected 0a2d43a26e68 and two others, got %s, %s and %s", none, first, second)
	}
}

// The mirror is in the base before the setup script pulls images, and clones have it.
func TestDockerMirror_RunsInBase(t *testing.T) {
	p := withScript(nestedPool(), setupFile(t, testSetup))
	p.Instance.DockerMirror = testMirror
	bt := newBaseTest(t, baseOptions{pools: []config.PoolConfig{p}})
	written := ""
	bt.b.onExec = func(id string, cmd []string, stdin io.Reader) *types.ExecResult {
		if len(cmd) < 3 {
			return nil
		}
		switch cmd[2] {
		case readDockerConfigScript:
			return &types.ExecResult{Stdout: "none\n"}
		case writeDockerConfigScript:
			content, _ := io.ReadAll(stdin)
			written = string(content)
			bt.b.record("mirror %s", id)
			return &types.ExecResult{}
		}
		return nil
	}
	r := bt.run("p1")
	bt.wantState(r.ID, StateIdle, "")
	build := strings.Replace(bt.base(0), types.BasePrefix, types.BuildPrefix, 1)
	bt.want([]string{"mirror", "docker install", "setup"}, "mirror "+build, "docker install "+build, "setup "+build+" "+testSetup)
	if !strings.Contains(written, testMirror) {
		t.Errorf("Expected the mirror in the configuration, got %q", written)
	}
}

// A runner without cloning gets the mirror of its pool too.
func TestDockerMirror_WithoutCloning(t *testing.T) {
	tt := newTracked(t)
	tt.b.typ = types.BackendFirecracker
	tt.b.results = map[string]*types.ExecResult{readDockerConfigScript: {Stdout: "none\n"}}
	p := tt.m.poolMgr.Get("test-pool").Config
	p.Instance.DockerMirror = testMirror
	tt.m.poolMgr = pool.NewManager([]config.PoolConfig{p}, tt.s, tt.m.log)
	id, err := tt.m.CreateRunner(context.Background(), "test-pool", fakeJIT)
	if err != nil {
		t.Fatal(err)
	}
	tt.m.wg.Wait()
	tt.want(id, StateIdle, true)
	logs, err := tt.m.GetLogs(context.Background(), id)
	if err != nil || strings.Count(logs, strings.TrimSpace(noDockerText)) != 1 {
		t.Errorf("Expected one line about Docker, got %q, %v", logs, err)
	}
}
