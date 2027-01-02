package doctor

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend"
	"github.com/josegonzalez/actions-runner-vm/internal/shell"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

func TestBackends(t *testing.T) {
	s := newSetup(t)
	s.backends = dockerBackend + "  - {name: unused, type: incus-vm, project: p, remote: pi1}\n"
	o := s.run()
	o.expect(OK, "backend local")
	o.expect(Warning, "backend unused", "arvm starts without this backend: ", "incus", "Install incus")
	o.only("backend unused")

	s.tool("incus", `echo "$*" >>`+shell.Join(filepath.Join(s.home, "args")))
	s.check().only()
	want := "--project p list pi1: --format csv -c n\n--project p project show pi1:p\n"
	if args, err := os.ReadFile(filepath.Join(s.home, "args")); err != nil || string(args) != want {
		t.Errorf("Expected the commands of the server, got %q, %v", args, err)
	}
	s.tool("incus", "exit 1")
	s.check().expect(Warning, "backend unused", "exit status 1", "Find the reason with: incus --project p info pi1:")

	// arvm does not start if none works
	s.tool("docker", `echo '{"runc":{}}'`)
	o = s.check()
	o.expect(Problem, "backend unused", "exit status 1")
	o.expect(Problem, "backend local", "docker runtime sysbox-runc is not installed", "sysbox-runc")
	if o.problems != 2 {
		t.Errorf("Expected two problems, got %d", o.problems)
	}
	s.tool("docker", "echo 'permission denied: /var/run/docker.sock' >&2; exit 1")
	s.check().expect(Problem, "backend local", "permission denied: /var/run/docker.sock", "Find the reason with: docker info")
}

func TestBackends_Unreachable(t *testing.T) {
	for _, tt := range []struct{ kind, tool, more, list, reason string }{
		{"incus-vm", "incus", ", project: p, remote: pi1", "--project p list pi1: --format csv -c n", "incus --project p info pi1:"},
		{"incus-container", "incus", "", "list --format csv -c n", "incus info"},
		{"lxd", "lxc", "", "list --format csv -c n", "lxc info"},
		{"lxd", "lxc", ", project: p, remote: pi1", "--project p list pi1: --format csv -c n", "lxc --project p info pi1:"},
	} {
		for _, other := range []bool{false, true} {
			s := newSetup(t)
			s.backends = "  - {name: local, type: " + tt.kind + tt.more + "}\n"
			status, start := Problem, ""
			if other {
				s.backends += "  - {name: other, type: docker}\n"
				start = "arvm starts without this backend, so there are no runners for the pool p1: "
			}
			args := filepath.Join(s.home, "args")
			s.tool(tt.tool, `echo "$*" >>`+shell.Join(args)+`; echo "Error: The daemon is not started" >&2; exit 1`)
			o := s.run()
			found := o.expect(status, "backend local", "Find the reason with: "+tt.reason+". ")
			if !strings.HasPrefix(found.text, start) || strings.Count(found.text, "The daemon is not started") != 1 {
				t.Errorf("Expected %q and the reason once, got %s", start, found.text)
			}
			o.only("backend local")
			if got, err := os.ReadFile(args); err != nil || string(got) != tt.list+"\n" {
				t.Errorf("Expected %q, got %q, %v", tt.list, got, err)
			}
		}
	}
}

func TestBackends_Pools(t *testing.T) {
	const image = "labels: [linux], instance: {image: x}}\n"
	pool := func(name, backend string) string {
		return "  - {name: " + name + ", backend: " + backend + ", " + image
	}
	off := func(name, backend string) string {
		return "  - {name: " + name + ", enabled: false, backend: " + backend + ", " + image
	}
	const start = "arvm starts without this backend"
	for _, tt := range []struct {
		name, pools string
		want        Status
		text        string
	}{
		{"others work", pool("p1", "broken") + pool("p2", "local"), Warning, start + ", so there are no runners for the pool p1: "},
		{"all fail", pool("p1", "broken") + pool("p2", "broken"), Problem, start + ", so there are no runners for the pools p1, p2: "},
		{"many", pool("p1", "broken") + pool("p2", "broken") + pool("p3", "broken") + pool("p4", "broken") + pool("p5", "broken"),
			Problem, "the pools p1, p2, p3 and 2 more: "},
		{"only a disabled one works", pool("p1", "broken") + off("p2", "local"), Problem, "the pool p1: "},
		{"only a disabled one fails", off("p1", "broken") + pool("p2", "local"), Warning, start + ": "},
		{"all disabled", off("p1", "broken"), Warning, start + ": "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newSetup(t)
			s.backends = dockerBackend + "  - {name: broken, type: lxd}\n"
			s.pools = tt.pools
			s.tool("lxc", "echo no daemon >&2; exit 1")
			o := s.run()
			o.expect(tt.want, "backend broken", tt.text, "no daemon")
			o.expect(OK, "backend local")
			if want := map[Status]int{Problem: 1}[tt.want]; o.problems != want {
				t.Errorf("Expected %d problems, got %d:\n%s", want, o.problems, o.text)
			}
		})
	}
}

// Networks and profiles that a pool uses but its backend does not have.
func TestBackends_Resources(t *testing.T) {
	const more = ", project: p, remote: pi1"
	incus := "{network: runners, profiles: [default, gpu], image: x}"
	for _, tt := range []struct {
		name, kind, tool, more, instance string
		asked                            []string
		missing                          string // What the tool does not find
		want                             string
	}{
		{"incus", "incus-vm", "incus", "", incus, []string{"network show runners", "profile show default", "profile show gpu"}, "", ""},
		{"incus network", "incus-container", "incus", more, incus,
			[]string{"--project p network show pi1:runners", "--project p profile show pi1:default", "--project p profile show pi1:gpu"},
			"runners", "the instance.network runners of the pools p1, p2 cannot be used: "},
		{"lxd profile", "lxd", "lxc", more, incus,
			[]string{"--project p network show pi1:runners", "--project p profile show pi1:default", "--project p profile show pi1:gpu"},
			"gpu", "the instance.profiles entry gpu of the pools p1, p2 cannot be used: "},
		{"docker", "docker", "docker", ", remote: ssh://pi1", "{network: runners, profiles: [gpu], image: x}",
			[]string{"-H ssh://pi1 network inspect --format {{.Name}} runners"}, "runners", "the instance.network runners of the pools p1, p2 cannot be used: "},
		{"docker default", "docker", "docker", "", "{network: default, image: x}", nil, "", ""},
		{"not set", "incus-vm", "incus", "", "{image: x}", nil, "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newSetup(t)
			s.backends = "  - {name: local, type: " + tt.kind + tt.more + "}\n  - {name: other, type: docker}\n"
			if tt.kind == "docker" {
				s.backends = "  - {name: local, type: docker" + tt.more + "}\n"
			}
			s.pools = "  - {name: p1, backend: local, labels: [linux], instance: " + tt.instance + "}\n" +
				"  - {name: p2, backend: local, labels: [linux], instance: " + tt.instance + "}\n"
			if tt.kind != "docker" {
				s.pools += "  - {name: p3, backend: other, labels: [linux], instance: {image: x, network: elsewhere}}\n"
			}
			args := filepath.Join(s.home, "args")
			missing := tt.missing
			if missing == "" {
				missing = "nothing"
			}
			s.tool(tt.tool, `case "$*" in
*" show "*|*" inspect "*) case "$*" in *"project show"*) ;; *) echo "$*" >>`+shell.Join(args)+` ;; esac ;;
*info*) echo '{"sysbox-runc":{}}' ;;
esac
case "$*" in *`+missing+`) echo "Error: not found" >&2; exit 1 ;; esac`)
			o := s.run()
			if tt.want == "" {
				o.expect(OK, "backend local", tt.kind)
			} else {
				o.expect(Warning, "backend local", tt.want, "not found", "backends.md#networks-and-profiles")
			}
			if o.problems != 0 {
				t.Errorf("Expected no problem, got:\n%s", o.text)
			}
			got, err := os.ReadFile(args)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			want := strings.Join(tt.asked, "\n")
			if strings.TrimSpace(string(got)) != want {
				t.Errorf("Expected each name once:\n%s\ngot:\n%s", want, got)
			}
		})
	}
}

// What a command changed wins over the configuration.
func TestBackends_ChangedPools(t *testing.T) {
	s := newSetup(t)
	s.backends = dockerBackend + "  - {name: broken, type: lxd}\n"
	s.pools = "  - {name: p1, backend: broken, labels: [linux], instance: {image: x}}\n" +
		"  - {name: p2, enabled: false, backend: local, labels: [linux], instance: {image: x}}\n"
	s.tool("lxc", "echo no daemon >&2; exit 1")
	db, _ := s.database(s.server(), 0)
	s.run().expect(Problem, "backend broken", "no runners for the pool p1: ")
	if err := db.UpsertPoolState(&store.PoolState{Name: "p2", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	s.check().expect(Warning, "backend broken", "no runners for the pool p1: ")
	if err := errors.Join(db.UpsertPoolState(&store.PoolState{Name: "p1"}), db.DeletePoolState("p2")); err != nil {
		t.Fatal(err)
	}
	s.check().expect(Warning, "backend broken", "arvm starts without this backend: ")
}

// Backends get the time that the server gives them.
func TestBackends_Slow(t *testing.T) {
	d := &doctor{}
	if d.setDefaults(); d.BackendLimit != backend.InitializeLimit {
		t.Errorf("Expected the limit of the server, got %s", d.BackendLimit)
	}
	for _, other := range []bool{false, true} {
		s := newSetup(t)
		s.backends = "  - {name: local, type: orbstack}\n"
		if other {
			s.backends += "  - {name: other, type: docker}\n"
		}
		s.tool("orb", "/bin/sleep 3; echo 'Version: 2.3.1 (2030100)'")
		s.opts.Limit = 2 * time.Second
		o := s.run()
		o.expect(OK, "backend local")
		o.expect(OK, "Orbstack version")
	}
}

func TestBackends_SameTime(t *testing.T) {
	s := newSetup(t)
	s.backends = dockerBackend + "  - {name: other, type: lxd}\n"
	// Each one waits until the other one has started
	wait := func(me, other string) string {
		return "echo >" + shell.Join(filepath.Join(s.home, me)) + "; until [ -e " + shell.Join(filepath.Join(s.home, other)) + " ]; do /bin/sleep 0.1; done; "
	}
	s.tool("docker", wait("a", "b")+`echo '{"sysbox-runc":{}}'`)
	s.tool("lxc", wait("b", "a")+"echo 5.0")
	s.run().only()

	s.tool("docker", "exec /bin/sleep 60")
	s.tool("lxc", "exec /bin/sleep 60")
	s.opts.BackendLimit = 5 * time.Second
	start := time.Now()
	o := s.check()
	if took := time.Since(start); took >= 10*time.Second {
		t.Errorf("Expected the time of one backend, took %s", took)
	}
	o.expect(Problem, "backend local", "timed out after 5s")
	o.expect(Problem, "backend other", "timed out after 5s")
}

// The version of an Orbstack that does not work is not looked up.
func TestBackends_OrbstackUnavailable(t *testing.T) {
	s := newSetup(t)
	s.backends = dockerBackend + "  - {name: orb, type: orbstack}\n"
	o := s.run()
	o.expect(Warning, "backend orb", "Install orb")
	o.expect(Skipped, "Orbstack version", `"backend orb"`)
}

// The free disk space of an Orbstack backend is compared with its min_free_disk_gb,
// whether the backend works or not.
func TestBackends_OrbstackDisk(t *testing.T) {
	const gib = 1 << 30
	failure := errors.New("failure")
	for _, tt := range []struct {
		name   string
		limit  string
		free   uint64
		err    error
		status Status
		parts  []string
	}{
		{name: "enough", limit: "40", free: 40 * gib, status: OK, parts: []string{"40.0 GB free, at least 40"}},
		{name: "low", limit: "40", free: 39*gib + gib/2, status: Warning, parts: []string{
			"only 39.5 GB free in ", "HUAQ24HBR6.dev.orbstack/data, less than min_free_disk_gb: 40, so arvm creates no runners on it",
			"Delete files that you do not need, or lower max_runners or instance.disk_gb of its pools",
		}},
		{name: "unknown", limit: "40", err: failure, status: Skipped, parts: []string{"the free space of ", "is unknown: failure"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newSetup(t)
			data := filepath.Join(s.home, "Library", "Group Containers", "HUAQ24HBR6.dev.orbstack", "data")
			if err := os.MkdirAll(data, 0o700); err != nil {
				t.Fatal(err)
			}
			s.opts.Free = func(dir string) (uint64, error) {
				if dir == data || dir == s.home {
					return tt.free, tt.err
				}
				return 212e9, nil
			}
			s.backends = dockerBackend + "  - {name: orb, type: orbstack, min_free_disk_gb: " + tt.limit + "}\n"
			o := s.run()
			o.expect(tt.status, "disk of backend orb", tt.parts...)
			o.only("backend orb", "Orbstack version", "disk of backend orb", "disk") // The database is below the home directory too
		})
	}

	s := newSetup(t)
	s.backends = dockerBackend + "  - {name: orb, type: orbstack}\n"
	if found := s.run().find("disk of backend orb"); len(found) != 0 {
		t.Errorf("Expected no check without min_free_disk_gb, got %+v", found)
	}
}

// The client of Incus creates its configuration and cache if they are missing.
func TestBackends_IncusConfiguration(t *testing.T) {
	s := newSetup(t)
	t.Setenv("INCUS_CONF", "")
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	s.backends = "  - {name: local, type: incus-vm}\n"
	s.tool("incus", `echo "$HOME ${INCUS_CONF:-none}" >`+shell.Join(filepath.Join(s.bin, "env"))+`; /bin/mkdir -p "$HOME/.cache/incus"; echo 6.0`)
	env := func() string {
		t.Helper()
		text, err := os.ReadFile(filepath.Join(s.bin, "env"))
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	s.run().only()
	if got := env(); !strings.HasPrefix(got, tmp) || strings.Contains(got, "none") {
		t.Errorf("Expected a temporary directory, got %s", got)
	}
	if _, err := os.Stat(filepath.Join(s.home, ".cache")); !os.IsNotExist(err) {
		t.Errorf("Expected nothing in the home directory, got %v", err)
	}
	if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
		t.Errorf("Expected the temporary directory to be deleted, got %v, %v", left, err)
	}

	// An existing one can have the remote
	s.write(filepath.Join(s.home, ".config", "incus", "config.yml"), "", 0o600)
	s.check().only()
	if got, want := env(), s.home+" none\n"; got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}
}

func TestBackends_Runtime(t *testing.T) {
	s := newSetup(t)
	s.backends = "  - {name: local, type: docker, settings: {runtime: 'my secret: abc'}}\n"
	o := s.run()
	o.expect(Problem, "backend local", "settings.runtime is not the name of a runtime")
	if strings.Contains(o.text, "secret") {
		t.Errorf("Expected the value not to be printed, got:\n%s", o.text)
	}
}

func TestFirecracker(t *testing.T) {
	s := newSetup(t)
	kernel := s.write(filepath.Join(s.home, "vmlinux"), "", 0o600)
	s.backends = "  - {name: local, type: firecracker, settings: {kernel: " + kernel + "}}\n"
	called := filepath.Join(s.home, "called")
	s.tool("firecracker", "echo Firecracker v1.13.0")
	for _, name := range []string{"sysctl", "iptables", "ssh-keygen"} {
		s.tool(name, "echo "+name+" >>"+shell.Join(called))
	}
	if err := os.MkdirAll(filepath.Join(s.home, ".local/share/arvm"), 0o700); err != nil {
		t.Fatal(err)
	}
	s.run()
	before := snapshot(t, s.home)
	o := s.check()
	expectSame(t, before, snapshot(t, s.home))
	o.expect(OK, "Firecracker files", ".local/share/arvm/firecracker, which arvm creates")
	o.only("backend local")
	if os.Geteuid() != 0 {
		o.expect(Problem, "backend local", "firecracker.md#host-requirements")
	}

	s.tool("firecracker", "exit 1")
	s.check().expect(Problem, "backend local", "firecracker not available: exit status 1")

	// The server creates another directory with its parents
	dir := filepath.Join(s.home, "a/b")
	s.backends = "  - {name: local, type: firecracker, settings: {kernel: " + kernel + ", data_dir: " + dir + "}}\n"
	s.run().expect(OK, "Firecracker files", dir)
	if os.Geteuid() != 0 {
		s.write(filepath.Join(dir, "images", "x"), "", 0o600)
		s.chmod(filepath.Join(dir, "images"), 0o500)
		s.check().expect(Problem, "Firecracker files", filepath.Join(dir, "images"))
	}
}

func TestOrbstackVersion(t *testing.T) {
	const limits = ", memory_mb: 4096"
	for _, tt := range []struct {
		version, settings, limits string
		want                      Status
		parts                     []string
	}{
		{"Version: 2.1.1 (2010100)", "", "", Problem, []string{"2.1.1", "2.1.2 or later", "orb update"}},
		{"Version: 2.1.1 (2010100)", ", settings: {isolated: 'false'}", "", OK, nil},
		{"Version: 2.1.2 (2010200)", "", "", OK, nil},
		{"Version: 2.1.2 (2010200)", "", limits, Problem, []string{"memory_mb", "2.2.0 or later"}},
		{"Version: 2.1.2 (2010200)", ", settings: {isolated: 'false'}", limits, Problem, []string{"2.2.0 or later"}},
		{"Version: 2.2.0 (2020000)", "", limits, OK, []string{"2.2.0"}},
		{"Version: 10.0.0 (2020000)", "", limits, OK, []string{"10.0.0"}},
		{"unknown", "", limits, Skipped, nil},
	} {
		s := newSetup(t)
		s.backends = "  - {name: local, type: orbstack" + tt.settings + "}\n"
		s.pools = "  - {name: p1, backend: local, labels: [linux], instance: {image: x" + tt.limits + "}}\n"
		s.tool("orb", "echo '"+tt.version+"'")
		o := s.run()
		o.expect(tt.want, "Orbstack version", tt.parts...)
		o.only("Orbstack version")
	}

	// The limits of pools on another backend do not count
	s := newSetup(t)
	s.backends = "  - {name: local, type: orbstack}\n  - {name: other, type: docker}\n"
	s.pools = "  - {name: p1, backend: other, labels: [linux], instance: {image: x, memory_mb: 4096}}\n"
	s.tool("orb", "echo 'Version: 2.1.2 (2010200)'")
	s.run().only()

	s = newSetup(t)
	s.backends = "  - {name: local, type: orbstack}\n"
	o := s.run()
	o.expect(Problem, "backend local", "Install orb")
	o.expect(Skipped, "Orbstack version", `"backend local"`)
}

// assertions returns what pmset -g assertions prints while caffeinate runs a
// program.
func assertions(kind, program string, pid int) string {
	return "Assertion status system-wide:\n   PreventUserIdleSystemSleep     1\nListed by owning process:\n" +
		"   pid 1265(Amphetamine): [0x00000b2600018c91] 573:54:04 PreventUserIdleSystemSleep named: \"x\"  \n" +
		"   pid 39458(caffeinate): [0x001f919b0001a5f6] 00:00:01 " + kind + " named: \"caffeinate command-line tool\"  \n" +
		"\tDetails: caffeinate asserting on behalf of '" + program + "' (pid " + strconv.Itoa(pid) + ")\n" +
		"\tLocalized=THE CAFFEINATE TOOL IS PREVENTING SLEEP.\n"
}

func TestSleep(t *testing.T) {
	const system = "PreventUserIdleSystemSleep"
	for _, tt := range []struct {
		name, settings, assertions string
		want                       Status
		part                       string
	}{
		{"sleeps", " sleep                1", "", Warning, "after 1 minute"},
		{"prevented by others", " sleep                10 (sleep prevented by powerd)", "", Warning, "after 10 minutes"},
		{"disabled", " SleepDisabled\t\t1\nCurrently in use:\n sleep                1", "", OK, ""},
		{"not disabled", " SleepDisabled\t\t0\nCurrently in use:\n sleep                1", "", Warning, "caffeinate -i arvm serve"},
		{"never", " sleep                0", "", OK, ""},
		{"other settings", " Sleep On Power Button 1\n disksleep            10\n displaysleep         5\n sleep                0", "", OK, ""},
		{"caffeinate for arvm", " sleep 1", assertions(system, "/opt/homebrew/opt/actions-runner-vm/bin/arvm", 7), OK, "caffeinate"},
		{"caffeinate for arvm in PATH", " sleep 1", assertions(system, "arvm", 7), OK, "caffeinate"},
		{"caffeinate for another program", " sleep 1", assertions(system, "make", 7), Warning, ""},
		{"caffeinate for the display", " sleep 1", assertions("PreventUserIdleDisplaySleep", "arvm", 7), Warning, ""},
		{"caffeinate for these checks", " sleep 1", assertions(system, "arvm", os.Getpid()), Warning, ""},
		{"details of another program", " sleep 1", strings.ReplaceAll(assertions(system, "arvm", 7), "(caffeinate)", "(other)"), Warning, ""},
		{"unknown", "nothing", "", Skipped, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newSetup(t)
			s.opts.GOOS = "darwin"
			settings := s.write(filepath.Join(s.home, "settings"), tt.settings+"\n", 0o600)
			listed := s.write(filepath.Join(s.home, "assertions"), tt.assertions, 0o600)
			s.tool("pmset", `if [ "$*" = "-g" ]; then /bin/cat `+settings+`; else /bin/cat `+listed+`; fi`)
			o := s.run()
			o.expect(tt.want, "sleep", tt.part)
			o.only("sleep")
		})
	}
}

func TestSleep_Linux(t *testing.T) {
	if o := newSetup(t).run(); len(o.find("sleep")) != 0 {
		t.Errorf("Expected no line on Linux, got:\n%s", o.text)
	}
}

// Nothing stays behind if the checks are stopped or a command keeps running.
func TestRun_DeletesTemporaryFiles(t *testing.T) {
	for _, stopped := range []bool{true, false} {
		s := newSetup(t)
		t.Setenv("INCUS_CONF", "")
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		started := filepath.Join(s.bin, "started")
		s.backends = "  - {name: local, type: incus-vm}\n"
		s.tool("incus", "/bin/sleep 20 &\necho x >"+shell.Join(started)+"\nexec /bin/sleep 20")
		ctx, cancel := context.WithCancel(t.Context())
		if stopped {
			go func() {
				defer cancel()
				for ctx.Err() == nil {
					if _, err := os.Stat(started); err == nil {
						return
					}
					time.Sleep(10 * time.Millisecond)
				}
			}()
		} else {
			s.opts.BackendLimit = 2 * time.Second
		}
		s.configure()
		_, err := Run(ctx, s.options(io.Discard))
		cancel()
		if stopped != errors.Is(err, errStopped) {
			t.Errorf("Expected an error only if the checks were stopped, got %v", err)
		}
		if _, err := os.Stat(started); err != nil {
			t.Errorf("Expected incus to run, got %v", err)
		}
		if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
			t.Errorf("Expected nothing to be left (stopped: %v), got %v, %v", stopped, left, err)
		}
	}
}
