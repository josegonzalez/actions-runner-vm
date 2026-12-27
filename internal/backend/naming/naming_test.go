package naming

import (
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func TestRunnerName(t *testing.T) {
	name := RunnerName("linux", "1a2b3c4d-5e6f")
	if name != "arvm-linux-1a2b3c4d" {
		t.Errorf("Expected arvm-linux-1a2b3c4d, got %s", name)
	}
	if len(name)-len("linux") != extraLen {
		t.Errorf("Expected runner names to add %d characters, got %d", extraLen, len(name)-len("linux"))
	}
}

func TestCheckPoolName(t *testing.T) {
	long := func(n int) string { return strings.Repeat("a", n) }
	tests := []struct {
		backend types.BackendType
		accept  []string
		reject  []string
	}{
		{types.BackendIncusVM,
			[]string{"linux", "Linux-ARM", "1linux", "-linux", "linux-", long(49)},
			[]string{"team/linux", "linux_arm", "linux.arm", ".", "..", "linüx", long(50)}},
		{types.BackendIncusContainer,
			[]string{"linux", "Linux", "1linux", long(49)},
			[]string{"team/linux", "linux_arm", "linux arm", long(50)}},
		{types.BackendLXD,
			[]string{"linux", "Linux", "1linux", "-linux", long(49)},
			[]string{"team/linux", "linux_arm", "linux.arm", long(50)}},
		{types.BackendDocker,
			[]string{"linux", "Linux", "linux_arm", "linux.arm", "1linux", "-linux", "...", long(50)},
			[]string{"team/linux", ".", "..", "linux arm", "linux:arm", long(51)}},
		{types.BackendOrbstack,
			[]string{"linux", "Linux", "linux.arm", "1linux", "-linux", long(49)},
			[]string{"team/linux", ".", "..", "linux_arm", "linux+arm", long(50)}},
		{types.BackendFirecracker,
			[]string{"linux", "linux-arm", "1linux", "-linux", long(49)},
			[]string{"team/linux", "Linux", "linux_arm", "linux.arm", "../x", long(50)}},
		{types.BackendType("unknown"),
			[]string{"linux", "Linux_ARM", long(100)},
			[]string{"team/linux", ".", ".."}},
	}
	for _, tt := range tests {
		for _, name := range tt.accept {
			if err := CheckPoolName(tt.backend, name); err != nil {
				t.Errorf("%s: expected %q to be accepted, got %v", tt.backend, name, err)
			}
			if !ValidInstanceName(tt.backend, RunnerName(name, "1a2b3c4d")) {
				t.Errorf("%s: expected the instance name for pool %q to be valid", tt.backend, name)
			}
		}
		for _, name := range tt.reject {
			if err := CheckPoolName(tt.backend, name); err == nil {
				t.Errorf("%s: expected %q to be rejected", tt.backend, name)
			}
		}
	}
}

func TestCheckPoolNameErrors(t *testing.T) {
	tests := []struct {
		backend types.BackendType
		name    string
		want    string
	}{
		{types.BackendDocker, "team/linux", "must not contain a slash"},
		{types.BackendFirecracker, "Linux", "firecracker pool names may contain only lowercase letters, digits and hyphens"},
		{types.BackendLXD, strings.Repeat("a", 50), "lxd pool names must be at most 49 characters"},
		{types.BackendDocker, strings.Repeat("a", 51), "docker pool names must be at most 50 characters"},
	}
	for _, tt := range tests {
		err := CheckPoolName(tt.backend, tt.name)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s %q: expected an error containing %q, got %v", tt.backend, tt.name, tt.want, err)
		}
	}
}

func TestValidInstanceName(t *testing.T) {
	if !ValidInstanceName(types.BackendFirecracker, "arvm-linux-1a2b3c4d") {
		t.Error("Expected arvm-linux-1a2b3c4d to be valid")
	}
	for _, name := range []string{"", "arvm-Linux-1a2b3c4d", "../x", strings.Repeat("a", 64)} {
		if ValidInstanceName(types.BackendFirecracker, name) {
			t.Errorf("Expected %q to be invalid for firecracker", name)
		}
	}
	if !ValidInstanceName(types.BackendDocker, strings.Repeat("a", 64)) {
		t.Error("Expected a 64 character docker name to be valid")
	}
	if !ValidInstanceName(types.BackendType("unknown"), "any/name") {
		t.Error("Expected unknown backend types to accept any name")
	}
}

func TestRunnerIDPrefix(t *testing.T) {
	for name, want := range map[string]string{
		RunnerName("linux", "0a1b2c3d-7a53-4c0e-9b2e-3d1f4a5b6c7d"):     "0a1b2c3d",
		RunnerName("linux-x64", "ffffffff-7a53-4c0e-9b2e-3d1f4a5b6c7d"): "ffffffff",
		"":                       "",
		"0a1b2c3d":               "",
		"arvm-0a1b2c3d":          "",
		"other-pool-0a1b2c3d":    "",
		"arvm-pool-0a1b2c3":      "",
		"arvm-pool-0a1b2c3x":     "",
		"arvm-pool-":             "",
		"arvm--0a1b2c3d":         "",
		"arvm-pool-0a1b2c3d-old": "",
		"arvm-pool-0a1b2c3d\n":   "",
	} {
		if got := RunnerIDPrefix(name); got != want {
			t.Errorf("Expected %q for %q, got %q", want, name, got)
		}
	}
}

func TestParseMark(t *testing.T) {
	const id = "aaaaaaaaaaaaaaaa"
	if got := Mark(id, "n1"); got != id+"/n1" {
		t.Errorf("Unexpected mark %q", got)
	}
	if got := Mark("", "n1"); got != "" {
		t.Errorf("Expected no mark without a server, got %q", got)
	}
	long := strings.Repeat("a", 64)
	for mark, want := range map[string][2]string{
		id + "/n1":            {id, "n1"},
		id + "/a.b_C-9":       {id, "a.b_C-9"},
		id + "/" + long:       {id, long},
		id + "/" + long + "a": {},
		id + "/a/b":           {},
		id + "/a\nb":          {},
		id + "/n1\n":          {},
		id + "/a\x1b[2J":      {},
		id + "/ä":             {},
		id + "/x          a        arvm-l-22222222  2026-12-23 08:35  this server": {},
		"":                     {},
		id:                     {},
		id + "/":               {},
		"/n1":                  {},
		"AAAAAAAAAAAAAAAA/n1":  {},
		"aaaaaaaaaaaaaaa/n1":   {},
		"aaaaaaaaaaaaaaaaa/n1": {},
		"x" + id + "/n1":       {},
	} {
		server, instance, ok := ParseMark(mark)
		if got := [2]string{server, instance}; got != want || ok != (want[0] != "") {
			t.Errorf("Expected %q for %q, got %q and %t", want, mark, got, ok)
		}
	}
}

// The longest name of each backend must be valid in a mark, with all of its characters.
func TestParseMark_OwnNames(t *testing.T) {
	const id = "aaaaaaaaaaaaaaaa"
	for backend, r := range rules {
		for _, c := range "aZ09-_." {
			pool := strings.Repeat(string(c), r.maxLen-extraLen)
			if CheckPoolName(backend, pool) != nil {
				continue
			}
			name := RunnerName(pool, "1a2b3c4d")
			if server, instance, ok := ParseMark(Mark(id, name)); !ok || server != id || instance != name {
				t.Errorf("%s: expected a valid mark for %s, got %q, %q and %t", backend, name, server, instance, ok)
			}
		}
	}
}
