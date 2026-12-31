package orbstack

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/backendtest"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// fakeOrb stands in for the orb command. It keeps a file per machine, so that
// concurrent calls do not conflict, and appends its arguments to a log. The
// command named in the file "fail" exits with 1, and the one in "hang" leaves a
// child behind and does not end.
const fakeOrb = `#!/bin/sh
echo "$*" >>"$FAKE_ORB/calls"
env >>"$FAKE_ORB/variables"
if [ "$(cat "$FAKE_ORB/fail" 2>/dev/null)" = "$1" ]; then echo "cannot $1" >&2; exit 1; fi
if [ "$(cat "$FAKE_ORB/hang" 2>/dev/null)" = "$1" ]; then sleep 30 & touch "$FAKE_ORB/hanging"; wait; fi
machines="$FAKE_ORB/machines"
case "$1" in
  list)
    separator=
    printf '['
    for file in "$machines"/*; do
      [ -f "$file" ] || continue
      printf '%s{"name":"%s","state":"%s"}' "$separator" "$(basename "$file")" "$(cat "$file")"
      separator=,
    done
    echo ']' ;;
  create) for name; do :; done; echo running >"$machines/$name" ;;
  clone) [ -f "$machines/$2" ] && [ ! -e "$machines/$3" ] && echo stopped >"$machines/$3" ;;
  start) echo running >"$machines/$2" ;;
  stop) echo stopped >"$machines/$2" ;;
  rename) mv "$machines/$2" "$machines/$3" ;;
  delete) rm "$machines/$2" ;;
  info) cat "$FAKE_ORB/info" ;;
  run)
    cat "$FAKE_ORB/stdout" 2>/dev/null
    if [ -s "$FAKE_ORB/stderr" ]; then cat "$FAKE_ORB/stderr" >&2; exit 1; fi ;;
  config|version) ;;
  *) exit 64 ;;
esac
`

func TestEnvironment(t *testing.T) {
	allowed := []string{
		"PATH=/bin", "HOME=/h", "USER=u", "LOGNAME=u", "TMPDIR=/t", "TERM=xterm", "COLORTERM=truecolor", "LANG=C", "LC_ALL=C", "LC_CTYPE=",
	}
	other := []string{
		"HTTPS_PROXY=x", "http_proxy=x", "ORBENV=PATH", "WSLENV=PATH", "MY_PATH=x", "PATH_=x", "TERM_PROGRAM=x", "LC_=x", "path=x", "X=PATH=x", "PATH", "",
	}
	if got := Environment(slices.Concat(other, allowed, other)); !slices.Equal(got, allowed) {
		t.Errorf("Expected %q, got %q", allowed, got)
	}
	// A command with nil gets the whole environment of arvm
	for _, environment := range [][]string{other, nil} {
		if got := Environment(environment); got == nil || len(got) != 0 {
			t.Errorf("Expected an empty list that is not nil, got %#v", got)
		}
	}
}

// orb would pass them on to the machine, where every job can read them.
func TestOrbVariables(t *testing.T) {
	o := newOrbTest(t)
	hidden := []string{"HTTPS_PROXY", "http_proxy", "NO_PROXY", "ALL_PROXY", "DOCKER_HOST", "DISPLAY", "TERM_PROGRAM", "ORBENV", "WSLENV", "MADE_UP", "MY_PATH"}
	for _, name := range hidden {
		t.Setenv(name, "from-arvm")
	}
	t.Setenv("LC_ALL", "C")
	// The values can be secrets of whoever runs the test
	names := regexp.MustCompile(`(?m)^\w+=`)
	for name, call := range map[string]func(ctx context.Context) error{
		"create": func(ctx context.Context) error {
			_, err := o.b.Create(ctx, types.InstanceSpec{Name: "m1", Image: "ubuntu"})
			return err
		},
		"exec": func(ctx context.Context) error {
			_, err := o.b.Exec(ctx, "m1", []string{"true"}, nil)
			return err
		},
		"initialize": o.b.Initialize,
		"version": func(ctx context.Context) error {
			_, _ = InstalledVersion(ctx) // The stand-in has none
			return nil
		},
	} {
		o.write("variables", "")
		if err := call(t.Context()); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		variables, err := os.ReadFile(filepath.Join(o.dir, "variables"))
		if err != nil {
			t.Fatal(err)
		}
		if got := string(variables); strings.Contains(got, "from-arvm") || !strings.Contains(got, "LC_ALL=C\n") || !strings.Contains(got, "HOME=") {
			t.Errorf("%s: expected only the short list of variables, got %q", name, names.FindAllString(got, -1))
		}
	}
}

func TestDiskUse(t *testing.T) {
	o := newOrbTest(t, "m1")
	if !o.b.MeasuresDisk() {
		t.Error("Expected that it measures disks")
	}
	hostile := "\x1b[31msecret\n" + strings.Repeat("x", 1000)
	for _, tt := range []struct {
		stdout string
		fail   string // What orb prints to stderr before it fails
		want   int64  // -1 for an error
	}{
		{"821628\t/", "", 821628 << 10},
		{"0 /", "", 0},
		{"821628\t/", "du: cannot access '/tmp/x': No such file or directory", 821628 << 10},
		{"", "", -1},
		{"", hostile, -1},
		{hostile, hostile, -1},
		{"821628", "", -1},
		{"-5\t/", "", -1},
		{"1\t/\n2\t/", "", -1},
		{strings.Repeat("9", 30) + "\t/", "", -1},
	} {
		o.write("stdout", tt.stdout)
		o.write("stderr", tt.fail)
		size, err := o.b.DiskUse(t.Context(), "m1")
		if tt.want < 0 && err == nil || tt.want >= 0 && (err != nil || size != tt.want) {
			t.Errorf("Expected %d for %q, got %d, %v", tt.want, tt.stdout, size, err)
		}
		if err != nil && (len(err.Error()) > 100 || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "\x1b")) {
			t.Errorf("Expected an error without the output of the machine, got %q", err)
		}
	}
	calls, err := os.ReadFile(filepath.Join(o.dir, "calls"))
	if err != nil || strings.Contains(string(calls), "sync") {
		t.Errorf("Expected that no file system is written out, got %s, %v", calls, err)
	}
}

// The script that measures runs with the tools that a machine has.
func TestDiskScript(t *testing.T) {
	for _, tools := range [][]string{{"du"}, {"nice", "du"}, {"nice", "ionice", "du"}} {
		bin := t.TempDir()
		for _, name := range tools {
			script := "#!/bin/sh\necho " + name + " \"$*\"\nif [ " + name + " != du ]; then shift 2; exec \"$@\"; fi\n"
			if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("/bin/sh", "-c", diskScript)
		cmd.Env = []string{"PATH=" + bin}
		output, err := cmd.CombinedOutput()
		want := map[int]string{
			1: "du -sxk /\n",
			2: "nice -n 19 du -sxk /\ndu -sxk /\n",
			3: "nice -n 19 ionice -c 3 du -sxk /\nionice -c 3 du -sxk /\ndu -sxk /\n",
		}[len(tools)]
		if err != nil || string(output) != want {
			t.Errorf("With %v, expected %q, got %q, %v", tools, want, output, err)
		}
	}
}

// orbTest is a backend that uses the fake orb command.
type orbTest struct {
	*testing.T
	b   *Backend
	dir string
}

func newOrbTest(t *testing.T, machines ...string) *orbTest {
	t.Helper()
	b, err := New(config.BackendConfig{Name: "test"}, logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	o := &orbTest{T: t, b: b, dir: t.TempDir()}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "orb"), []byte(strings.ReplaceAll(fakeOrb, "$FAKE_ORB", o.dir)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(o.dir, "machines"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range machines {
		o.write(filepath.Join("machines", name), "stopped")
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return o
}

func (o *orbTest) write(name, content string) {
	o.Helper()
	if err := os.WriteFile(filepath.Join(o.dir, name), []byte(content), 0o644); err != nil {
		o.Fatal(err)
	}
}

func (o *orbTest) want(want ...string) {
	o.Helper()
	data, err := os.ReadFile(filepath.Join(o.dir, "calls"))
	if err != nil {
		o.Fatal(err)
	}
	if got := strings.Split(strings.TrimSpace(string(data)), "\n"); !slices.Equal(got, want) {
		o.Errorf("Expected the commands\n%s\ngot\n%s", strings.Join(want, "\n"), strings.Join(got, "\n"))
	}
}

func TestClone(t *testing.T) {
	limits := types.InstanceSpec{Name: "arvm-p.1-x", CPUs: 2, MemoryMB: 4096, DiskGB: 10}
	all := []string{
		"clone base arvm-p.1-x",
		"config set machine.arvm-p.1-x.cpu 2",
		"config set machine.arvm-p.1-x.memory_mib 4096",
		"config set machine.arvm-p.1-x.disk_bytes 10737418240",
		"start arvm-p.1-x",
	}
	tests := []struct {
		name string
		spec types.InstanceSpec
		fail string
		want []string
	}{
		{"limits", limits, "", all},
		{"one limit", types.InstanceSpec{Name: "arvm-p.1-x", MemoryMB: 4096}, "", []string{all[0], all[2], all[4]}},
		{"no limits", types.InstanceSpec{Name: "arvm-p.1-x"}, "", []string{all[0], all[4]}},
		{"clone fails", limits, "clone", all[:1]},
		{"config fails", limits, "config", all[:2]},
		{"start fails", limits, "start", all},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := newOrbTest(t, "base")
			o.write("fail", tt.fail)
			instance, err := o.b.Clone(context.Background(), "base", tt.spec)
			o.want(tt.want...)
			if tt.fail != "" {
				if err == nil || !strings.Contains(err.Error(), "cannot "+tt.fail) {
					t.Errorf("Expected the output of the command that failed, got %v", err)
				}
				return
			}
			if err != nil || instance.ID != "arvm-p.1-x" || instance.Status != types.StatusRunning {
				t.Errorf("Expected a running instance, got %+v and %v", instance, err)
			}
		})
	}
}

func TestSealBase(t *testing.T) {
	const name, base = "arvm.build.0123456789ab.202612251134", "arvm.base.0123456789ab.202612251134"
	all := []string{
		"run -m " + name + " -u root truncate -s 0 /etc/machine-id",
		"stop " + name,
		"rename " + name + " " + base,
	}
	for i, fail := range []string{"run", "stop", "rename", ""} {
		o := newOrbTest(t, name)
		o.write("fail", fail)
		if err := o.b.SealBase(context.Background(), name, base); (err != nil) != (fail != "") {
			t.Errorf("Unexpected result when %q fails: %v", fail, err)
		}
		o.want(all[:min(i+1, len(all))]...)
	}
}

func TestListBases(t *testing.T) {
	const build, base = "arvm.build.0123456789ab.202612251134", "arvm.base.0123456789ab.202612251134"
	o := newOrbTest(t, "ubuntu", "arvm-p1-01234567", "arvm.other", build, base)
	names, err := o.b.ListBases(context.Background())
	slices.Sort(names)
	if err != nil || !slices.Equal(names, []string{base, build}) {
		t.Errorf("Expected both, got %v and %v", names, err)
	}

	o.write("fail", "list")
	if _, err := o.b.ListBases(context.Background()); err == nil {
		t.Error("Expected an error")
	}
}

// A command must end with its context, even if a child keeps its output open.
func TestCommandEndsWithContext(t *testing.T) {
	o := newOrbTest(t, "base")
	o.write("hang", "clone")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer cancel()
		for ctx.Err() == nil {
			if _, err := os.Stat(filepath.Join(o.dir, "hanging")); err == nil {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	start := time.Now()
	if _, err := o.b.Clone(ctx, "base", types.InstanceSpec{Name: "m"}); !errors.Is(err, context.Canceled) {
		t.Errorf("Expected the context's error, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 20*time.Second {
		t.Errorf("Expected the command to end soon, took %s", elapsed)
	}
}

func TestBaseKey_MissingUserData(t *testing.T) {
	o := newOrbTest(t)
	if _, err := o.b.BaseKey(types.InstanceSpec{UserData: filepath.Join(o.dir, "missing")}); err == nil || !strings.Contains(err.Error(), "user_data") {
		t.Errorf("Expected an error that names the setting, got %v", err)
	}
}

func TestGetMissing(t *testing.T) {
	o := newOrbTest(t, "other")
	if _, err := o.b.Get(t.Context(), "runner"); !errors.Is(err, types.ErrInstanceNotFound) {
		t.Errorf("Expected ErrInstanceNotFound, got %v", err)
	}
	o.write("fail", "list")
	if _, err := o.b.Get(t.Context(), "runner"); err == nil || errors.Is(err, types.ErrInstanceNotFound) {
		t.Errorf("Expected another error, got %v", err)
	}
}

func TestStoppedCommandsReturn(t *testing.T) {
	b, err := New(config.BackendConfig{Name: "test"}, logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	backendtest.CheckStops(t, []string{"orb"}, map[string]func(ctx context.Context) error{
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
	})
}

func TestLongErrors(t *testing.T) {
	b, err := New(config.BackendConfig{Name: "test"}, logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	backendtest.CheckLongErrors(t, b, "orb")
}

// An older Orbstack prints the reason first, and then a long description of all flags.
func TestCreate_UnknownFlag(t *testing.T) {
	backendtest.StandIn(t, map[string]string{"orb": "{ echo 'Error: unknown flag: --cpus'; head -c 5000 /dev/zero | tr '\\0' x; echo ' the reason'; } >&2\nexit 1"})
	b, err := New(config.BackendConfig{Name: "test"}, logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = b.Create(t.Context(), types.InstanceSpec{Name: "vm", Image: "ubuntu", CPUs: 1})
	if err == nil || !strings.Contains(err.Error(), "need Orbstack 2.2.0 or later") || !strings.HasSuffix(err.Error(), "output: unknown flag: --cpus") {
		t.Errorf("Expected the needed version and the flag, got %v", err)
	}
	// Other commands do not have such a description
	backendtest.CheckLongError(t, "Start", 1, b.Start(t.Context(), "vm"))

	// The path of a file can have these words too
	for _, output := range []string{"Error: open /tmp/unknown flag.yaml: permission denied", "Reading /tmp/unknown flag.yaml\nError: disk full"} {
		backendtest.StandIn(t, map[string]string{"orb": "echo '" + output + "' >&2\nexit 1"})
		_, err := b.Create(t.Context(), types.InstanceSpec{Name: "vm", Image: "ubuntu"})
		if err == nil || strings.Contains(err.Error(), "need Orbstack") || !strings.HasSuffix(err.Error(), "output: "+output) {
			t.Errorf("Expected only the output %q, got %v", output, err)
		}
	}
}

func TestOutputLimits(t *testing.T) {
	backendtest.CheckLimit(t, "orb", "version", 1, func(ctx context.Context) error { _, err := InstalledVersion(ctx); return err })
}

func TestList(t *testing.T) {
	const base = "arvm.base.0123456789ab.202612251134"
	o := newOrbTest(t, "arvm-p1-01234567", base)
	got, err := o.b.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	backendtest.CheckListed(t, got, []types.ListedInstance{
		{ID: "arvm-p1-01234567", Name: "arvm-p1-01234567"},
		{ID: base, Name: base},
	})

	o.write("fail", "list")
	if _, err := o.b.List(t.Context()); err == nil {
		t.Error("Expected an error")
	}
}

// Orbstack has no place for a mark.
func TestCreate_NoMark(t *testing.T) {
	o := newOrbTest(t)
	if _, err := o.b.Create(t.Context(), types.InstanceSpec{Name: "m1", Image: "ubuntu", Server: "aaaaaaaaaaaaaaaa"}); err != nil {
		t.Fatal(err)
	}
	calls, err := os.ReadFile(filepath.Join(o.dir, "calls"))
	if err != nil || strings.Contains(string(calls), "aaaaaaaaaaaaaaaa") {
		t.Errorf("Expected calls without the ID, got %s and %v", calls, err)
	}
}
