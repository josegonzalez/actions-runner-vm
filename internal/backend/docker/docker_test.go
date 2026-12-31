package docker

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/backendtest"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/shell"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func TestNew(t *testing.T) {
	cfg := config.BackendConfig{
		Name:   "test-docker",
		Type:   "docker",
		Remote: "ssh://pi@pi1",
	}
	log := logging.New("debug")

	backend, err := New(cfg, log)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if backend == nil {
		t.Fatal("Expected backend, got nil")
	}
	if backend.runtime != DefaultRuntime {
		t.Errorf("Expected runtime=%s, got %s", DefaultRuntime, backend.runtime)
	}
}

func TestNewCustomRuntime(t *testing.T) {
	cfg := config.BackendConfig{
		Name:     "test-docker",
		Settings: map[string]string{"runtime": "runc"},
	}
	backend, _ := New(cfg, logging.New("debug"))

	if backend.runtime != "runc" {
		t.Errorf("Expected runtime=runc, got %s", backend.runtime)
	}
}

func TestType(t *testing.T) {
	backend, _ := New(config.BackendConfig{Name: "test"}, logging.New("debug"))

	if backend.Type() != types.BackendDocker {
		t.Errorf("Expected type=docker, got %s", backend.Type())
	}
}

func TestName(t *testing.T) {
	backend, _ := New(config.BackendConfig{Name: "my-docker"}, logging.New("debug"))

	if backend.Name() != "my-docker" {
		t.Errorf("Expected name=my-docker, got %s", backend.Name())
	}
}

func TestDockerCmdHost(t *testing.T) {
	b1, _ := New(config.BackendConfig{Name: "test"}, logging.New("debug"))
	if got := strings.Join(b1.dockerCmd(context.Background(), "ps").Args, " "); got != "docker ps" {
		t.Errorf("Expected docker ps, got %s", got)
	}

	b2, _ := New(config.BackendConfig{Name: "test", Remote: "ssh://pi@pi1"}, logging.New("debug"))
	if got := strings.Join(b2.dockerCmd(context.Background(), "ps").Args, " "); got != "docker -H ssh://pi@pi1 ps" {
		t.Errorf("Expected docker -H ssh://pi@pi1 ps, got %s", got)
	}
}

func TestRunArgs(t *testing.T) {
	backend, _ := New(config.BackendConfig{Name: "test"}, logging.New("debug"))

	got := strings.Join(backend.runArgs(types.InstanceSpec{
		Name:     "runner",
		Image:    "nestybox/ubuntu-jammy-systemd-docker",
		CPUs:     2,
		MemoryMB: 2048,
		DiskGB:   20,
	}), " ")
	want := "run -d --name runner --hostname runner --runtime sysbox-runc --cpus 2 --memory 2048m nestybox/ubuntu-jammy-systemd-docker"
	if got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}

	got = strings.Join(backend.runArgs(types.InstanceSpec{Name: "runner", Image: "i", Server: "aaaaaaaaaaaaaaaa"}), " ")
	want = "run -d --name runner --hostname runner --runtime sysbox-runc --label arvm.server=aaaaaaaaaaaaaaaa/runner i"
	if got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}

	got = strings.Join(backend.runArgs(types.InstanceSpec{Name: "runner", Image: "i", Network: "runners", PidsLimit: 4096, ShmMB: 1024}), " ")
	want = "run -d --name runner --hostname runner --runtime sysbox-runc --network runners --pids-limit 4096 --shm-size 1024m i"
	if got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}
}

func TestParseInspect(t *testing.T) {
	output := []byte(`[{
		"Name": "/runner",
		"Created": "2026-11-07T10:00:00Z",
		"State": {"Status": "running", "StartedAt": "2026-11-07T10:00:01Z"},
		"NetworkSettings": {"Networks": {"bridge": {"IPAddress": "172.17.0.2"}}}
	}]`)

	instance, err := parseInspect(output)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if instance.ID != "runner" {
		t.Errorf("Expected ID=runner, got %s", instance.ID)
	}
	if instance.Status != types.StatusRunning {
		t.Errorf("Expected status=running, got %s", instance.Status)
	}
	if instance.IPAddress != "172.17.0.2" {
		t.Errorf("Expected IP=172.17.0.2, got %s", instance.IPAddress)
	}

	if _, err := parseInspect([]byte(`[]`)); err == nil {
		t.Error("Expected error for empty inspect output")
	}
}

func TestParseInspectExit(t *testing.T) {
	code := func(i int) *int { return &i }
	for name, tt := range map[string]struct {
		state string
		code  *int
		oom   bool
	}{
		"stopped":                     {`{"Status": "exited", "ExitCode": 137, "OOMKilled": false}`, code(137), false},
		"out of memory":               {`{"Status": "exited", "ExitCode": 137, "OOMKilled": true}`, code(137), true},
		"stopped without an error":    {`{"Status": "exited", "ExitCode": 0}`, code(0), false},
		"dead":                        {`{"Status": "dead", "ExitCode": 1}`, code(1), false},
		"running":                     {`{"Status": "running", "ExitCode": 0}`, nil, false},
		"running, but lost a process": {`{"Status": "running", "ExitCode": 0, "OOMKilled": true}`, nil, false},
		"paused":                      {`{"Status": "paused", "ExitCode": 0}`, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			i, err := parseInspect([]byte(`[{"Name": "/runner", "State": ` + tt.state + `}]`))
			if err != nil {
				t.Fatal(err)
			}
			if (i.ExitCode == nil) != (tt.code == nil) || tt.code != nil && *i.ExitCode != *tt.code || i.OutOfMemory != tt.oom {
				t.Errorf("Expected %v and %v, got %+v", tt.code, tt.oom, i)
			}
		})
	}
}

func TestParseInspectIPAddress(t *testing.T) {
	cases := []struct {
		name     string
		settings string
		want     string
	}{
		{"before docker 29", `{"IPAddress": "172.17.0.2"}`, "172.17.0.2"},
		{"several networks", `{"Networks": {
			"c": {"IPAddress": "172.20.0.2"},
			"b": {"IPAddress": "172.19.0.2"},
			"a": {"IPAddress": ""}
		}}`, "172.19.0.2"},
		{"stopped", `{"Networks": {"bridge": {"IPAddress": ""}}}`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			instance, err := parseInspect([]byte(`[{"Name": "/runner", "NetworkSettings": ` + c.settings + `}]`))
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if instance.IPAddress != c.want {
				t.Errorf("Expected IP %q, got %q", c.want, instance.IPAddress)
			}
		})
	}
}

func TestReadyCommand(t *testing.T) {
	want := []string{"sh", "-c", "command -v docker >/dev/null 2>&1 || exit 0; docker info >/dev/null 2>&1"}
	got := readyCommand()
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("Expected %q, got %q", want, got)
	}
}

func TestDeleteRemovesVolumes(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\necho \"$*\" >> "+calls+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))

	b, err := New(config.BackendConfig{Name: "test"}, logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	for _, force := range []bool{true, false} {
		if err := b.Delete(context.Background(), "x", force); err != nil {
			t.Fatalf("Unexpected error: %v", err)
		}
	}

	got, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if want := "rm -f -v x\nrm -v x\n"; string(got) != want {
		t.Errorf("Expected calls %q, got %q", want, got)
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

// TestGetMissing checks that only an answer of the host says that an instance
// does not exist.
func TestGetMissing(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	b, _ := New(config.BackendConfig{Name: "test", Remote: "ssh://pi@pi1"}, logging.New("error"))
	for _, tt := range []struct {
		name, script string
		missing      bool
	}{
		{"missing", `echo '[]'; echo "Error: No such container: runner" >&2; exit 1`, true},
		{"missing in later versions", `echo '[]'; echo "Error response from daemon: no such container: runner" >&2; exit 1`, true},
		{"no answer", `echo "error during connect: ssh: connect to host pi1 port 22: Operation timed out" >&2; exit 1`, false},
	} {
		if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\n"+tt.script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Get(t.Context(), "runner"); err == nil || errors.Is(err, types.ErrInstanceNotFound) != tt.missing {
			t.Errorf("%s: unexpected error: %v", tt.name, err)
		}
	}
}

func TestStoppedCommandsReturn(t *testing.T) {
	b, err := New(config.BackendConfig{Name: "test"}, logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	backendtest.CheckStops(t, []string{"docker"}, map[string]func(ctx context.Context) error{
		"Initialize": b.Initialize,
		"Create": func(ctx context.Context) error {
			_, err := b.Create(ctx, types.InstanceSpec{Name: "vm", Image: "image"})
			return err
		},
		"Get":    func(ctx context.Context) error { _, err := b.Get(ctx, "vm"); return err },
		"List":   func(ctx context.Context) error { _, err := b.List(ctx); return err },
		"Delete": func(ctx context.Context) error { return b.Delete(ctx, "vm", true) },
		"Start":  func(ctx context.Context) error { return b.Start(ctx, "vm") },
		"Stop":   func(ctx context.Context) error { return b.Stop(ctx, "vm", true) },
		"CopyFile": func(ctx context.Context) error {
			return b.CopyFile(ctx, "vm", strings.NewReader("text"), "/file", 0o600)
		},
	})
}

// fakeDocker returns a backend whose docker command is this script.
func fakeDocker(t *testing.T, script string) *Backend {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := New(config.BackendConfig{Name: "test"}, logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestExecInput(t *testing.T) {
	dir := t.TempDir()
	calls, dst := filepath.Join(dir, "calls"), filepath.Join(dir, "it's a copy")
	// Runs the command on this host
	b := fakeDocker(t, "printf '<%s>' \"$@\" >"+shell.Join(calls)+"\nshift 3\nexec \"$@\"\n")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	const plain = "<exec><-i><vm>"
	const null = plain + "<sh><-c><" + nullScript + "><sh>"
	checkArgs := func(name, want string) {
		t.Helper()
		if args, err := os.ReadFile(calls); err != nil || string(args) != want {
			t.Errorf("%s: expected %s, got %s, %v", name, want, args, err)
		}
	}
	for _, tt := range []struct {
		name         string
		stdin        io.Reader
		args, stdout string
	}{
		{"nil", nil, null, "it's a\n"},
		{"empty", strings.NewReader(""), null, "it's a\n"},
		{"input", strings.NewReader("x"), plain, "xit's a\n"},
		{"unknown size", io.MultiReader(strings.NewReader("x")), plain, "xit's a\n"},
	} {
		result, err := b.Exec(ctx, "vm", []string{"sh", "-c", `cat; echo "$1"; exit 3`, "sh", "it's a"}, tt.stdin)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", tt.name, err)
		}
		checkArgs(tt.name, tt.args+`<sh><-c><cat; echo "$1"; exit 3><sh><it's a>`)
		if result.ExitCode != 3 || result.Stdout != tt.stdout {
			t.Errorf("%s: expected exit 3 and stdout %q, got %d and %q", tt.name, tt.stdout, result.ExitCode, result.Stdout)
		}
	}
	for _, tt := range []struct{ name, content, args string }{
		{"empty file", "", null},
		{"file", "x", plain},
	} {
		_ = os.Remove(dst)
		if err := b.CopyFile(ctx, "vm", strings.NewReader(tt.content), dst, 0o640); err != nil {
			t.Fatalf("%s: unexpected error: %v", tt.name, err)
		}
		checkArgs(tt.name, tt.args+`<sh><-c><cat >"$1" && chmod "$2" "$1"><sh><`+dst+"><640>")
		info, err := os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(dst); err != nil || string(got) != tt.content || info.Mode() != 0o640 {
			t.Errorf("%s: expected %q with mode 640, got %q with %v, %v", tt.name, tt.content, got, info.Mode(), err)
		}
	}
	missing := filepath.Join(dir, "missing", "file")
	if err := b.CopyFile(ctx, "vm", strings.NewReader("x"), missing, 0o600); err == nil || !strings.Contains(err.Error(), missing) {
		t.Errorf("Expected an error with the message of the command, got %v", err)
	}
}

// Without input, docker must get one that is not empty and that ends after docker.
func TestExecInput_Open(t *testing.T) {
	// The garbage collection would close an input that Run forgets
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	for _, tt := range []struct {
		name, end string
		stop      bool
	}{
		// The pause gives an input that ends too early the time to show
		{"docker ends", `until [ -s "$input" ]; do sleep 0.01; done; sleep 0.2; cat "$input"`, false},
		{"docker is stopped", "exec sleep 60", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := filepath.Join(t.TempDir(), "input")
			// In some shells, a command in the background can only get the input through another file
			b := fakeDocker(t, "input="+shell.Join(input)+"\nexec 3<&0\n{ cat; echo ended; } <&3 >\"$input\" 2>&1 &\nexec 3<&-\n"+tt.end+"\n")
			// wait waits until the file has this content, and returns what it has
			wait := func(want string) string {
				for end := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
					if got, _ := os.ReadFile(input); string(got) == want || time.Now().After(end) {
						return string(got)
					}
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			if tt.stop {
				go func() {
					wait("\n")
					cancel()
				}()
			}
			result, err := b.Exec(ctx, "vm", []string{"true"}, nil)
			if tt.stop && err == nil {
				t.Error("Expected an error")
			}
			if !tt.stop && (err != nil || result.Stdout != "\n") {
				t.Errorf("Expected an input with a line break that has not ended, got %+v, %v", result, err)
			}
			if got := wait("\nended\n"); got != "\nended\n" {
				t.Errorf("Expected the end of an input with a line break, got %q", got)
			}
		})
	}
}

// If docker cannot start, nothing else closes the input.
func TestRun_StartError(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), filepath.Join(t.TempDir(), "missing"))
	_, err := Run(t.Context(), func(...string) *exec.Cmd { return cmd }, "vm", []string{"true"}, nil)
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Expected a missing program, got %v", err)
	}
	if _, err := cmd.Stdin.(*os.File).Stat(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("Expected a closed input, got %v", err)
	}
}

// A job can have removed or replaced /dev/null, and arvm still has to stop the job and read
// its output. The shell of this host runs the script with another path instead.
func TestNullScript(t *testing.T) {
	dir := t.TempDir()
	pipe := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, path, stdout string
		quiet              bool
	}{
		{"as usual", "/dev/null", "it's a\n", true},
		{"missing", filepath.Join(dir, "missing"), "input it's a\n", true},
		{"pipe", pipe, "input it's a\n", true},
		// Without a terminal, this device exists but cannot be opened
		{"cannot be opened", "/dev/tty", "input it's a\n", false},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		cmd := exec.CommandContext(ctx, "sh", "-c", strings.ReplaceAll(nullScript, "/dev/null", shell.Join(tt.path)), "sh", "sh", "-c", `cat; echo "$1"; exit 3`, "sh", "it's a")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		var stdout, stderr strings.Builder
		cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader("input "), &stdout, &stderr
		err := cmd.Run()
		cancel()
		if cmd.ProcessState.ExitCode() != 3 || stdout.String() != tt.stdout || (stderr.String() == "") != tt.quiet {
			t.Errorf("%s: expected exit 3 and stdout %q, got %v, %q and stderr %q", tt.name, tt.stdout, err, stdout.String(), stderr.String())
		}
	}
}

func TestLongErrors(t *testing.T) {
	b, err := New(config.BackendConfig{Name: "test"}, logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	backendtest.CheckLongErrors(t, b, "docker")
}

func TestOutputLimits(t *testing.T) {
	b, err := New(config.BackendConfig{Name: "test"}, logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	backendtest.CheckLimit(t, "docker", "info", 1, b.Initialize)
	backendtest.CheckLimit(t, "docker", "inspect", 16, func(ctx context.Context) error { _, err := b.Get(ctx, "vm"); return err })
	backendtest.CheckLimit(t, "docker", "ps", 64, func(ctx context.Context) error { _, err := b.List(ctx); return err })
}

// The client says which server it uses, whether a remote, a context or a variable chose it.
func TestOnThisHost(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	for _, tt := range []struct {
		remote, script string
		want           bool
	}{
		{"", "echo unix:///var/run/docker.sock", true},
		{"", "echo ssh://pi@pi1", false},
		{"", "echo unix:///var/run/docker.sock; exit 1", false},
		{"ssh://pi@pi1", `[ "$1 $2" = "-H ssh://pi@pi1" ] && echo "$2"`, false},
		{"unix:///x.sock", `[ "$1 $2 $3 $4" = "-H unix:///x.sock context inspect" ] && echo "$2"`, true},
	} {
		if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\n"+tt.script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		b, err := New(config.BackendConfig{Name: "test", Remote: tt.remote}, logging.New("error"))
		if err != nil {
			t.Fatal(err)
		}
		if got := b.OnThisHost(t.Context()); got != tt.want {
			t.Errorf("Expected %v for %q and %s", tt.want, tt.remote, tt.script)
		}
	}
}

func TestList(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	b, _ := New(config.BackendConfig{Name: "test", Remote: "ssh://pi@pi1"}, logging.New("error"))
	created := time.Date(2026, 12, 23, 8, 35, 6, 0, time.UTC)
	for _, tt := range []struct {
		name, output string
		want         []types.ListedInstance // nil for an error
	}{
		{"marked and not", `{"id":"0a","names":"arvm-l-11111111","mark":"aaaaaaaaaaaaaaaa/arvm-l-11111111","created":"2026-12-23 14:05:06 +0530 IST"}
{"id":"0b","names":"other/alias,web","mark":"","created":"2026-12-23 08:35:06 +0000 UTC"}
{"id":"0c","names":"db","mark":"","created":"2026-12-23 05:35:06 -0300 -03"}
`, []types.ListedInstance{
			{ID: "0a", Name: "arvm-l-11111111", Mark: "aaaaaaaaaaaaaaaa/arvm-l-11111111", CreatedAt: created},
			{ID: "0b", Name: "web", CreatedAt: created},
			{ID: "0c", Name: "db", CreatedAt: created},
		}},
		{"none", "", []types.ListedInstance{}},
		{"no JSON", "x\n", nil},
		{"JSON and more", `{"id":"0a","names":"n","mark":"","created":"2026-12-23 14:05:06 +0530 IST"}` + "\nx\n", nil},
		{"no time", `{"id":"0a","names":"n","mark":"","created":""}` + "\n", nil},
		{"no ID", `{"id":"","names":"n","mark":"","created":"2026-12-23 14:05:06 +0530 IST"}` + "\n", nil},
	} {
		script := "#!/bin/sh\nprintf '%s\\n' \"$@\" >'" + dir + "/args'\ncat <<'EOF'\n" + tt.output + "EOF\n"
		if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		got, err := b.List(t.Context())
		if (err != nil) != (tt.want == nil) {
			t.Errorf("%s: unexpected error: %v", tt.name, err)
		}
		backendtest.CheckListed(t, got, tt.want)
	}
	args, err := os.ReadFile(filepath.Join(dir, "args"))
	const reason = "permission denied while trying to connect to the Docker daemon socket"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\n{ head -c 100000 /dev/zero | tr '\\0' x; echo '"+reason+"'; } >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := b.List(t.Context()); err == nil || !strings.HasSuffix(err.Error(), reason) || len(err.Error()) > 2500 {
		t.Errorf("Expected a short error with the reason, got %v", err)
	}
	if want := "-H\nssh://pi@pi1\nps\n--all\n--no-trunc\n--format\n" + listFormat + "\n"; err != nil || string(args) != want {
		t.Errorf("Expected the arguments %q, got %q and %v", want, args, err)
	}
}
