package jobusage

import (
	"bytes"
	"database/sql"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// files are those of an instance at one look. An empty content removes the file.
type files map[string]string

func cgroup(cpuUsec, memory, active, inactive, slab int) files {
	return files{
		"/sys/fs/cgroup/cpu.stat":       fmt.Sprintf("usage_usec %d\nuser_usec 7\nsystem_usec 7\n", cpuUsec),
		"/sys/fs/cgroup/memory.current": fmt.Sprintln(memory),
		"/sys/fs/cgroup/memory.stat": fmt.Sprintf("anon 5\nfile 9\ninactive_anon 5\nactive_file %d\ninactive_file %d\nslab_reclaimable %d\nslab 99\n",
			active, inactive, slab),
	}
}

func proc(ticks, totalKB, availableKB int) files {
	return files{
		"/proc/stat":    fmt.Sprintf("cpu  %d 1 2 9999 8888 3 4 7777 0 0\ncpu0 1 1 1 1 1 1 1 1 1 1\n", ticks-10),
		"/proc/meminfo": fmt.Sprintf("MemTotal:       %d kB\nMemFree:        1 kB\nMemAvailable:   %d kB\n", totalKB, availableKB),
	}
}

// disk is what df prints. It is not a file of the instance.
func disk(usedKB int) files {
	return files{"/df": fmt.Sprintf("Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/root 99999999 %d 5 50%% /\n", usedKB)}
}

func with(all ...files) files {
	merged := files{}
	for _, f := range all {
		for name, content := range f {
			merged[name] = content
		}
	}
	return merged
}

var (
	worker   = files{"/proc/77/comm": Worker + "\n"}
	noWorker = files{"/proc/77/comm": ""}
)

// measure runs Script with one look at each of the files, after which the runner has
// ended, and returns the content of the file with the numbers after each look.
func measure(t *testing.T, kind, name string, looks ...files) []string {
	t.Helper()
	root := t.TempDir()
	write := func(path, content string, mode os.FileMode) {
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	apply := func(f files) {
		for name, content := range f {
			if content == "" {
				if err := os.RemoveAll(filepath.Join(root, name)); err != nil {
					t.Fatal(err)
				}
				continue
			}
			write(name, content, 0o600)
		}
	}
	// Each call of sleep waits until the test has read the numbers and changed the files
	write("bin/sleep", "#!/bin/bash\necho \"$1\" >&3; read -r _ <&4\n", 0o700)
	write("bin/df", "#!/bin/bash\ncat '"+root+"/df'\n", 0o700)
	apply(files{"/proc/42/cmdline": "./run.sh\x00", "/proc/42/comm": "run.sh\n", "/proc/1/comm": "init\n"})
	apply(looks[0])
	write(Path, "old", 0o600) // As in an image that was made from an instance

	script := strings.NewReplacer("/proc/", root+"/proc/", "/sys/", root+"/sys/", Path, root+Path).Replace(Script)
	cmd := exec.Command("bash", "-c", script, "arvm-usage", kind, "42", name)
	cmd.Env = []string{"PATH=" + root + "/bin:/usr/bin:/bin", "LC_ALL=C"}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	slept, sleeps, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = slept.Close() }()
	wakes, wake, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wake.Close() }()
	cmd.ExtraFiles = []*os.File{sleeps, wakes}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = sleeps.Close()
	_ = wakes.Close()

	var results []string
	var second *os.File
	for i := range looks {
		buf := make([]byte, 16)
		n, err := slept.Read(buf)
		if err != nil || string(buf[:n]) != "5\n" {
			t.Fatalf("Expected to sleep for 5 seconds after look %d, got %q, %v: %s", i, buf[:n], err, stderr.String())
		}
		content, err := os.ReadFile(root + Path)
		if err != nil && (i > 0 || !os.IsNotExist(err)) {
			t.Fatal(err)
		}
		results = append(results, strings.TrimSuffix(string(content), "\n"))
		if i == 1 {
			if second, err = os.Open(root + Path); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = second.Close() }()
		}
		if i+1 < len(looks) {
			apply(looks[i+1])
		} else {
			apply(files{"/proc/42/cmdline": ""})
			write("proc/42/cmdline", "", 0o600) // As that of a zombie
		}
		if _, err := wake.WriteString("\n"); err != nil {
			t.Fatal(err)
		}
	}
	if err := cmd.Wait(); err != nil {
		t.Errorf("Expected the script to end with the runner, got %v", err)
	}
	// Who reads the file while the script writes must not get a part of it
	if second != nil {
		if content, err := io.ReadAll(second); err != nil || strings.TrimSuffix(string(content), "\n") != results[1] {
			t.Errorf("Expected a new file for each look, got %q, %v", content, err)
		}
	}
	return results
}

func TestScript(t *testing.T) {
	for name, tc := range map[string]struct {
		kind, worker string
		looks        []files
		want         []string
	}{
		"CPU from the look before the job": {"container", Worker, []files{
			cgroup(1000000, 10, 0, 0, 0), cgroup(101000000, 10, 0, 0, 0), with(cgroup(111000000, 10, 0, 0, 0), worker), cgroup(421000000, 10, 0, 0, 0),
		}, []string{"", "- 10 - -", "10000000 10 - 101000000", "320000000 10 - 101000000"}},
		"CPU after the end of the job": {"container", Worker, []files{
			cgroup(500, 10, 0, 0, 0), with(cgroup(1000, 10, 0, 0, 0), worker), with(cgroup(3000, 10, 0, 0, 0), noWorker),
		}, []string{"", "500 10 - 500", "2500 10 - 500"}},
		"only the first look": {"container", "", []files{cgroup(1000, 10, 0, 0, 0)}, []string{""}},
		"CPU without a job": {"container", Worker, []files{
			cgroup(1000000, 10, 0, 0, 0), cgroup(101000000, 10, 0, 0, 0),
		}, []string{"", "- 10 - -"}},
		"CPU of a runner without a worker": {"container", "", []files{
			cgroup(1000000, 10, 0, 0, 0), cgroup(1500000, 10, 0, 0, 0),
		}, []string{"", "500000 10 - 1000000"}},
		"memory without caches": {"container", "", []files{
			cgroup(1, 1000, 0, 0, 0), cgroup(1, 5000, 2000, 1500, 1000), cgroup(1, 2000, 0, 0, 0), cgroup(1, 1500, 0, 0, 0),
		}, []string{"", "0 500 - 1", "0 2000 - 1", "0 2000 - 1"}},
		"VM": {"vm", Worker, []files{
			with(proc(100, 4000, 3000), disk(10000)),
			with(proc(350, 4000, 1000), disk(14000), worker),
			with(proc(350, 4000, 2000), disk(11000)),
		}, []string{"", "2500000 3072000 4096000 1000000", "2500000 3072000 4096000 1000000"}},
		"VM ignores its cgroup":            {"vm", "", []files{with(cgroup(5, 5, 0, 0, 0), proc(10, 8, 4), disk(1)), cgroup(9, 9, 0, 0, 0)}, []string{"", "0 4096 0 100000"}},
		"VM without df":                    {"vm", "", []files{proc(10, 8, 4), {}}, []string{"", "0 4096 - 100000"}},
		"VM with a smaller disk":           {"vm", "", []files{with(proc(10, 8, 4), disk(100)), with(proc(10, 8, 4), disk(50))}, []string{"", "0 4096 0 100000"}},
		"container ignores the host":       {"container", "", []files{with(proc(100, 4000, 1000), disk(1)), {}}, []string{"", "- - - -"}},
		"container in the host's cgroup":   {"container", "", []files{with(proc(100, 4000, 1000), files{"/sys/fs/cgroup/cpu.stat": "usage_usec 5\n"}), {}}, []string{"", "- - - -"}},
		"numbers that are not there again": {"container", "", []files{cgroup(1, 5, 0, 0, 0), cgroup(1, 7, 0, 0, 0), {"/sys": ""}}, []string{"", "0 7 - 1", "0 7 - 1"}},
	} {
		t.Run(name, func(t *testing.T) {
			got := measure(t, tc.kind, tc.worker, tc.looks...)
			if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Errorf("Expected %q, got %q", tc.want, got)
			}
		})
	}
}

func TestScript_CannotWrite(t *testing.T) {
	script := strings.ReplaceAll(Script, Path, "/dev/null/usage")
	cmd := exec.Command("bash", "-c", script, "arvm-usage", "vm", fmt.Sprint(os.Getpid()), "")
	if err := cmd.Run(); err == nil || cmd.ProcessState.ExitCode() != 1 {
		t.Errorf("Expected the script to end at once, got %v", err)
	}
}

func TestScript_Quotes(t *testing.T) {
	if strings.Contains(Script, "'") {
		t.Error("Start cannot contain a script with single quotes")
	}
}

func TestKind(t *testing.T) {
	for typ, want := range map[types.BackendType]string{
		types.BackendIncusVM: "vm", types.BackendLXD: "vm", types.BackendFirecracker: "vm",
		types.BackendIncusContainer: "container", types.BackendDocker: "container", types.BackendOrbstack: "container",
	} {
		if got := Kind(typ); got != want {
			t.Errorf("Expected %s for %s, got %s", want, typ, got)
		}
	}
}

func TestParse(t *testing.T) {
	n := func(v int64) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: true} }
	for line, want := range map[string]Numbers{
		"1 2 3 4":    {n(1), n(2), n(3)},
		"0 0 0 0":    {n(0), n(0), n(0)},
		"- 5 - -":    {Memory: n(5)},
		"1 2 3 4 5":  {n(1), n(2), n(3)},
		"1 2 3 4 9":  {n(5), n(2), n(3)},
		"3 2 3 4 1":  {n(3), n(2), n(3)}, // The counter started again
		"1 2 3 - 9":  {n(1), n(2), n(3)},
		"- 2 - - 9":  {Memory: n(2)},
		"- 2 - 4 9":  {Memory: n(2)},
		"1 2 3 4 - ": {}, "1 2 3 4 x": {}, "1 2 3 4 5 6": {},
		"- - - -": {}, "": {}, "1 2 3": {}, "1 2 x 4": {}, "-1 2 3 4": {}, "+1 2 3 4": {}, "1e30 1 1 1": {}, "1  2 3": {},
		"1 2 9999999999999999 4": {}, "1 2 99999999999999999999999 4": {}, "1 2 3 4\n": {},
	} {
		if got := Parse(line); got != want {
			t.Errorf("Expected %+v for %q, got %+v", want, line, got)
		}
	}
}
