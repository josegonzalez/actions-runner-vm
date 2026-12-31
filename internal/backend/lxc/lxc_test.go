package lxc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/backendtest"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/cli"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

const listOutput = `[
	{
		"name": "runner-10",
		"status": "Running",
		"state": {"network": {"eth0": {"addresses": [
			{"family": "inet", "address": "10.0.0.10", "scope": "global"}
		]}}}
	},
	{
		"name": "runner-1",
		"status": "Running",
		"state": {"network": {
			"lo": {"addresses": [
				{"family": "inet", "address": "127.0.0.1", "scope": "local"}
			]},
			"docker0": {"addresses": [
				{"family": "inet", "address": "172.17.0.1", "scope": "global"}
			]},
			"br-0123456789ab": {"addresses": [
				{"family": "inet", "address": "172.18.0.1", "scope": "global"}
			]},
			"enp5s0": {"addresses": [
				{"family": "inet6", "address": "fd42::1", "scope": "global"},
				{"family": "inet", "address": "10.0.0.1", "scope": "global"}
			]},
			"enp6s0": {"addresses": [
				{"family": "inet", "address": "10.1.0.1", "scope": "global"}
			]}
		}}
	},
	{"name": "stopped", "status": "Stopped", "state": {"network": null}},
	{"name": "unknown", "status": "Error", "state": null}
]`

func TestParseList(t *testing.T) {
	cases := []struct {
		name   string
		status types.InstanceStatus
		ip     string
	}{
		{"runner-1", types.StatusRunning, "10.0.0.1"},
		{"runner-10", types.StatusRunning, "10.0.0.10"},
		{"stopped", types.StatusStopped, ""},
		{"unknown", types.StatusStopped, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			inst, err := ParseList([]byte(listOutput), c.name)
			if err != nil {
				t.Fatalf("ParseList: %v", err)
			}
			if inst.ID != c.name || inst.Name != c.name {
				t.Errorf("Expected %s, got ID=%s Name=%s", c.name, inst.ID, inst.Name)
			}
			if inst.Status != c.status {
				t.Errorf("Expected status %s, got %s", c.status, inst.Status)
			}
			if inst.IPAddress != c.ip {
				t.Errorf("Expected IP %q, got %q", c.ip, inst.IPAddress)
			}
		})
	}
}

func TestParseListErrors(t *testing.T) {
	// A longer name that matched the filter is not the instance
	if _, err := ParseList([]byte(`[{"name": "runner-10", "status": "Running"}]`), "runner-1"); err == nil {
		t.Error("Expected an error for a missing instance")
	}
	if _, err := ParseList([]byte("[]"), "runner-1"); err == nil {
		t.Error("Expected an error for an empty list")
	}
	if _, err := ParseList([]byte("not json"), "runner-1"); err == nil {
		t.Error("Expected an error for invalid JSON")
	}
}

func TestReadyCommand(t *testing.T) {
	cases := []struct {
		name  string
		init  string
		state string
		ready bool
	}{
		{"running", "/usr/lib/systemd/systemd", "running", true},
		{"degraded", "/usr/lib/systemd/systemd", "degraded", true},
		{"starting", "/usr/lib/systemd/systemd", "starting", false},
		{"no bus yet", "/usr/lib/systemd/systemd", "", false},
		{"stopping", "/usr/lib/systemd/systemd", "stopping", false},
		{"other init", "/bin/busybox", "", true},
		{"no init", "", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Stand in for the guest's commands
			bin := t.TempDir()
			for name, output := range map[string]string{"readlink": c.init, "systemctl": c.state} {
				script := fmt.Sprintf("#!/bin/sh\necho '%s'\n", output)
				if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			args := ReadyCommand()
			cmd := exec.Command(args[0], args[1:]...)
			cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
			if err := cmd.Run(); (err == nil) != c.ready {
				t.Errorf("Expected ready=%v, got error %v", c.ready, err)
			}
		})
	}
}

func TestLaunchError(t *testing.T) {
	const tooSmall = "disk_gb: 1 is too small for image ubuntu:24.04"
	cases := []struct {
		name   string
		diskGB int
		output string
		hint   string
	}{
		{"image larger", 1, "Error: Source image size (4294967296) exceeds specified volume size (1073741824)", tooSmall},
		{"shrink", 1, "Error: Cannot be shrunk", tooSmall},
		{"quota", 1, "write failed: Disk quota exceeded", tooSmall},
		{"device name", 1, `Error: Cannot override config for device "root": Device not found in profile devices`, "root disk named root"},
		{"unrelated", 1, "Error: not found", ""},
		{"disk_gb not set", 0, "write failed: Disk quota exceeded", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cause := errors.New("exit status 1")
			err := LaunchError(cause, []byte(c.output), types.InstanceSpec{Image: "ubuntu:24.04", DiskGB: c.diskGB})
			if !errors.Is(err, cause) || !strings.Contains(err.Error(), c.output) {
				t.Errorf("Expected the cause and output, got %v", err)
			}
			if !strings.Contains(err.Error(), c.hint) || (c.hint == "" && strings.Contains(err.Error(), "disk_gb")) {
				t.Errorf("Expected hint %q, got %v", c.hint, err)
			}
		})
	}
}

func TestLaunchErrorDevices(t *testing.T) {
	const (
		noRoot  = `Error: Cannot override config for device "root": Device not found in profile devices`
		noEth0  = `Error: Cannot override config for device "eth0": Device not found in profile devices`
		macvlan = `Error: Failed instance creation: Device validation failed for "eth0": Invalid device option "limits.max"`
	)
	size, disk, network := types.InstanceSpec{DiskGB: 1}, types.InstanceSpec{DiskMBPerSecond: 1}, types.InstanceSpec{NetworkMbitPerSecond: 1}
	for _, tc := range []struct {
		output string
		spec   types.InstanceSpec
		hint   string
	}{
		{noRoot, size, ", disk_gb needs a root disk named root in the instance's profiles"},
		{noRoot, disk, ", disk_mb_per_second needs a root disk named root in the instance's profiles"},
		{noRoot, types.InstanceSpec{DiskGB: 1, DiskMBPerSecond: 1}, ", disk_gb and disk_mb_per_second need a root disk named root in the instance's profiles"},
		{noRoot, network, ""},
		{noEth0, network, ", network_mbit_per_second needs a network device named eth0 in the instance's profiles, or a network"},
		{noEth0, disk, ""},
		{macvlan, network, ", network_mbit_per_second needs a network device of the type bridged, p2p or routed, or ovn with Incus"},
		{macvlan, disk, ""},
		{"Error: not found", network, ""},
	} {
		want := "failed to create instance" + tc.hint + ": " + "exit status 1, output: " + tc.output
		if err := LaunchError(errors.New("exit status 1"), []byte(tc.output), tc.spec); err.Error() != want {
			t.Errorf("Expected %q, got %q", want, err)
		}
	}
	long := []byte(noRoot + strings.Repeat("x", 5000))
	if err := LaunchError(errors.New("exit status 1"), long, size); !strings.Contains(err.Error(), "a root disk named root") || len(err.Error()) > 2500 {
		t.Errorf("Expected a short error with the hint, got %q", err)
	}
}

func TestSettingsArgs(t *testing.T) {
	if got := SettingsArgs(nil); len(got) != 0 {
		t.Errorf("Expected no arguments, got %q", got)
	}

	got := strings.Join(SettingsArgs(map[string]string{"user.b": "2", "user.a": "x=y", "boot.autostart": "false"}), " ")
	if want := "-c boot.autostart=false -c user.a=x=y -c user.b=2"; got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}
}

func TestLaunchConfig(t *testing.T) {
	if r, err := LaunchConfig(types.InstanceSpec{}); r != nil || err != nil {
		t.Errorf("Expected no config, got %v and %v", r, err)
	}

	file := filepath.Join(t.TempDir(), "user-data.yaml")
	if _, err := LaunchConfig(types.InstanceSpec{UserData: file}); err == nil || !strings.Contains(err.Error(), "failed to read user_data") {
		t.Errorf("Expected an error for a missing file, got %v", err)
	}

	// The CLIs parse it as YAML
	content := "#cloud-config\nruncmd:\n  - echo \"<a> & 'b'\" \\ \u00e9\t\n\n"
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := LaunchConfig(types.InstanceSpec{UserData: file})
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Config map[string]string `yaml:"config"`
	}
	if err := yaml.Unmarshal(data, &got); err != nil {
		t.Fatalf("Expected YAML, got %v", err)
	}
	if len(got.Config) != 1 || got.Config["cloud-init.user-data"] != content {
		t.Errorf("Expected the file's content, got %q", got.Config)
	}

	if err := os.WriteFile(file, []byte{0x1f, 0x8b, 0xff}, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LaunchConfig(types.InstanceSpec{UserData: file}); err == nil || !strings.Contains(err.Error(), "must be a text file") {
		t.Errorf("Expected an error for a binary file, got %v", err)
	}
}

func TestLaunchConfig_Size(t *testing.T) {
	most := (int(cli.InstanceAnswer)-answerRoom)/2 - len(`{"config":{"cloud-init.user-data":""}}`)
	file := filepath.Join(t.TempDir(), "user-data.yaml")
	for name, tc := range map[string]struct {
		content string
		fits    bool
	}{
		"largest":              {strings.Repeat("a", most), true},
		"one more":             {strings.Repeat("a", most+1), false},
		"line breaks":          {strings.Repeat("\n", most/2), true},
		"too many line breaks": {strings.Repeat("\n", most/2+1), false},
		"too many brackets":    {strings.Repeat("<", most/6+1), false},
	} {
		if err := os.WriteFile(file, []byte(tc.content), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LaunchConfig(types.InstanceSpec{UserData: file})
		if tc.fits && err != nil || !tc.fits && (err == nil || err.Error() != "user_data is too large for Incus and LXD: "+file) {
			t.Errorf("%s: expected fits=%v, got %v", name, tc.fits, err)
		}
	}
}

func TestWaitForUserData(t *testing.T) {
	exitCode := 0
	calls := 0
	exec := func(_ context.Context, _ string, cmd []string, _ io.Reader) (*types.ExecResult, error) {
		calls++
		if cmd[0] == "sh" {
			return &types.ExecResult{ExitCode: exitCode}, nil
		}
		return &types.ExecResult{}, nil
	}

	spec := types.InstanceSpec{Name: "runner", Image: "images:ubuntu/24.04"}
	if err := WaitForUserData(t.Context(), exec, spec); err != nil || calls != 0 {
		t.Errorf("Expected no commands without user data, got %d and %v", calls, err)
	}

	spec.UserData = "/u.yaml"
	if err := WaitForUserData(t.Context(), exec, spec); err != nil {
		t.Errorf("Unexpected error: %v", err)
	}

	exitCode = 1
	if err := WaitForUserData(t.Context(), exec, spec); err == nil || strings.Contains(err.Error(), "/cloud") {
		t.Errorf("Expected an error without a hint about the image, got %v", err)
	}

	exitCode = 127
	err := WaitForUserData(t.Context(), exec, spec)
	if err == nil || !strings.Contains(err.Error(), "does not contain cloud-init") || !strings.Contains(err.Error(), "images:ubuntu/24.04") {
		t.Errorf("Expected an error that names the image, got %v", err)
	}
}

func TestCheckAccess_OutputLimits(t *testing.T) {
	check := func(ctx context.Context) error {
		return CheckAccess(ctx, func(ctx context.Context, args ...string) *exec.Cmd { return exec.CommandContext(ctx, "incus", args...) }, "", "arvm")
	}
	backendtest.CheckLimit(t, "incus", "list", 64, check)
	backendtest.CheckLimit(t, "incus", "project", 64, check)
}

func TestDeviceArgs_LowestLimits(t *testing.T) {
	got := strings.Join(DeviceArgs(types.InstanceSpec{DiskMBPerSecond: 1, NetworkMbitPerSecond: 1}), " ")
	if want := "-d root,limits.max=1MB -d eth0,limits.max=1Mbit"; got != want {
		t.Errorf("Expected %q, got %q", want, got)
	}
}

func TestParseInstances(t *testing.T) {
	const mark = "aaaaaaaaaaaaaaaa/a"
	got, err := parseInstances([]byte(`[
		{"name": "offline", "status": "Error", "config": null, "created_at": "0001-01-01T00:00:00Z"},
		{"name": "a", "status": "Running", "config": {"user.arvm.server": "` + mark + `"}, "created_at": "2026-12-23T14:05:06+05:30"},
		{"name": "failed", "status": "Error", "config": {"user.arvm.server": "` + mark + `"}},
		{"name": "profile", "status": "Running", "config": {"limits.cpu": "2"}, "expanded_config": {"user.arvm.server": "` + mark + `"}}
	]`))
	if err == nil || !strings.HasSuffix(err.Error(), ": offline") {
		t.Errorf("Expected an error that only names the unreadable instance, got %v", err)
	}
	backendtest.CheckListed(t, got, []types.ListedInstance{
		{ID: "a", Name: "a", Mark: mark, CreatedAt: time.Date(2026, 12, 23, 8, 35, 6, 0, time.UTC)},
		{ID: "failed", Name: "failed", Mark: mark},
		{ID: "profile", Name: "profile"},
	})

	if got, err := parseInstances([]byte("[]")); err != nil || len(got) != 0 {
		t.Errorf("Expected nothing, got %v and %v", got, err)
	}
	if _, err := parseInstances([]byte("x")); err == nil {
		t.Error("Expected an error")
	}
}
