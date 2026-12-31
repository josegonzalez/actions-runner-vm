package firecracker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/shell"
)

func TestCheck(t *testing.T) {
	savedKVM, savedForward, savedEuid := kvmDevice, ipForwardFile, geteuid
	t.Cleanup(func() { kvmDevice, ipForwardFile, geteuid = savedKVM, savedForward, savedEuid })

	for _, tt := range []struct {
		name    string
		missing string // File that does not exist
		nat     string
		euid    int
		want    string // Part of the error
	}{
		{"works", "", "true", 0, ""},
		{"no program", "bin/firecracker", "true", 0, "firecracker not available"},
		{"no KVM", "kvm", "true", 0, "kvm not available"},
		{"no kernel", "vmlinux", "true", 0, "firecracker kernel not found"},
		{"not root", "", "true", 1000, "needs root"},
		{"no ssh-keygen", "bin/ssh-keygen", "true", 0, "ssh-keygen"},
		{"no iptables", "bin/iptables", "true", 0, "iptables"},
		{"no sysctl", "bin/sysctl", "true", 0, "sysctl"},
		{"no IP forwarding", "ip_forward", "true", 0, "cannot enable IP forwarding"},
		{"no iptables without NAT", "bin/iptables", "false", 0, ""},
		{"no IP forwarding without NAT", "ip_forward", "false", 0, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			data, called := filepath.Join(dir, "data"), filepath.Join(dir, "called")
			for _, path := range []string{data, filepath.Join(dir, "bin")} {
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			files := map[string]string{"kvm": "", "vmlinux": "", "ip_forward": "0", "bin/firecracker": "#!/bin/sh\necho Firecracker v1.13.0\n"}
			for _, name := range []string{"ssh-keygen", "iptables", "sysctl"} {
				files["bin/"+name] = "#!/bin/sh\necho " + name + " >>" + shell.Join(called) + "\n"
			}
			delete(files, tt.missing)
			for name, text := range files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", filepath.Join(dir, "bin"))
			kvmDevice, ipForwardFile = filepath.Join(dir, "kvm"), filepath.Join(dir, "ip_forward")
			geteuid = func() int { return tt.euid }

			b, err := New(config.BackendConfig{Name: "fc", Type: "firecracker", Settings: map[string]string{
				"kernel": filepath.Join(dir, "vmlinux"), "data_dir": data, "nat": tt.nat,
			}}, logging.New("error"))
			if err != nil {
				t.Fatal(err)
			}
			err = b.Check(t.Context())
			if (err == nil) != (tt.want == "") || err != nil && !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Expected %q, got %v", tt.want, err)
			}
			if entries, err := os.ReadDir(data); err != nil || len(entries) != 0 {
				t.Errorf("Expected an empty data directory, got %v, %v", entries, err)
			}
			if text, err := os.ReadFile(called); err == nil {
				t.Errorf("Expected no program that changes the host, got %s", text)
			}
		})
	}
}
