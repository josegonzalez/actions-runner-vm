package lxc

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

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
