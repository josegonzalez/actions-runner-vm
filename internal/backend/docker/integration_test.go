//go:build integration && linux

package docker

// Integration tests create real Docker containers. They need a Docker daemon
// with the runtime installed and one of:
//
//	ARVM_IT_DOCKER_IMAGE       image with an init and Docker, e.g. nestybox/ubuntu-jammy-systemd-docker
//	ARVM_IT_DOCKER_KATA_IMAGE  image that keeps running without an init, see testdata/Dockerfile (needs KVM)
//
// The runtimes can be changed with:
//
//	ARVM_IT_DOCKER_RUNTIME       runtime for ARVM_IT_DOCKER_IMAGE (default sysbox-runc)
//	ARVM_IT_DOCKER_KATA_RUNTIME  Kata runtime using QEMU (default kata)

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/backendtest"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/shell"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func integrationBackend(t *testing.T, runtime string) *Backend {
	t.Helper()
	settings := map[string]string{}
	if runtime != "" {
		settings["runtime"] = runtime
	}
	b, err := New(config.BackendConfig{Name: "docker-it", Type: "docker", Settings: settings}, logging.New("debug"))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := b.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	return b
}

func TestIntegrationContainer(t *testing.T) {
	image := backendtest.RequireEnv(t, "ARVM_IT_DOCKER_IMAGE")
	b := integrationBackend(t, os.Getenv("ARVM_IT_DOCKER_RUNTIME"))

	name := "arvm-it-docker"
	backendtest.Lifecycle(t, b, backendtest.Options{
		Spec:         types.InstanceSpec{Name: name, Image: image, CPUs: 2, MemoryMB: 2048},
		CheckNetwork: true,
		CheckLogs:    true,
		AfterReady: func(t *testing.T) {
			// The inner Docker daemon can run containers
			backendtest.MustExec(t, b, name, "docker", "run", "--rm", "hello-world")
			backendtest.CheckUsage(t, b, name, false)
		},
	})
}

// checkLimits checks the limits that a container of the spec has, both in Docker and in
// the container.
func checkLimits(t *testing.T, b *Backend, spec types.InstanceSpec) {
	t.Helper()
	output, err := exec.Command("docker", "inspect", "--format", "{{.HostConfig.PidsLimit}} {{.HostConfig.ShmSize}}", spec.Name).Output()
	if err != nil {
		t.Fatalf("docker inspect: %v", err)
	}
	if got, want := strings.TrimSpace(string(output)), fmt.Sprintf("%d %d", spec.PidsLimit, spec.ShmMB<<20); got != want {
		t.Errorf("Expected limits of %s, got %s", want, got)
	}

	if got := backendtest.MustExecInt(t, b, spec.Name, "sh", "-c", "df -m /dev/shm | tail -1 | awk '{print $2}'"); got != int64(spec.ShmMB) {
		t.Errorf("Expected %d MB in /dev/shm, got %d", spec.ShmMB, got)
	}
	// The processes end by themselves
	script := fmt.Sprintf("i=0; while [ $i -lt %d ]; do sleep 20 >/dev/null 2>&1 & i=$((i+1)); done", spec.PidsLimit+50)
	result, err := b.Exec(t.Context(), spec.Name, []string{"sh", "-c", script}, nil)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if result.ExitCode == 0 {
		t.Errorf("Expected starting more than %d processes to fail", spec.PidsLimit)
	}
	time.Sleep(25 * time.Second)
}

func TestIntegrationNetworkAndLimits(t *testing.T) {
	image := backendtest.RequireEnv(t, "ARVM_IT_DOCKER_IMAGE")
	b := integrationBackend(t, os.Getenv("ARVM_IT_DOCKER_RUNTIME"))
	const network = "arvm-it"
	if err := b.Find(t.Context(), types.SettingNetwork, network); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("Expected no network yet, got %v", err)
	}
	if output, err := exec.Command("docker", "network", "create", network).CombinedOutput(); err != nil {
		t.Fatalf("docker network create: %v, output: %s", err, output)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", network).Run() })
	for _, name := range []string{network, "bridge", "default"} {
		if err := b.Find(t.Context(), types.SettingNetwork, name); err != nil {
			t.Errorf("Expected the network %s, got %v", name, err)
		}
	}

	spec := types.InstanceSpec{Name: "arvm-it-network", Image: image, CPUs: 2, MemoryMB: 2048, Network: network, PidsLimit: 1000, ShmMB: 1024}
	backendtest.Lifecycle(t, b, backendtest.Options{
		Spec:         spec,
		CheckNetwork: true,
		AfterReady: func(t *testing.T) {
			output, err := exec.Command("docker", "inspect", "--format", "{{range $name, $_ := .NetworkSettings.Networks}}{{$name}} {{end}}", spec.Name).Output()
			if err != nil || strings.TrimSpace(string(output)) != network {
				t.Errorf("Expected only the network %s, got %q, %v", network, output, err)
			}
			checkLimits(t, b, spec)
			// Docker has its own DNS server at a local address in such a network, which
			// nested containers cannot use
			t.Logf("DNS of a nested container: %s", backendtest.MustExec(t, b, spec.Name, "docker", "run", "--rm", "alpine", "cat", "/etc/resolv.conf"))
			backendtest.MustExec(t, b, spec.Name, "docker", "run", "--rm", "alpine", "wget", "-q", "-O", "/dev/null", "https://github.com")
		},
	})
}

// The image does not start as a runner, so that the container is not created by arvm.
func TestIntegrationWithoutBash(t *testing.T) {
	backendtest.RequireEnv(t, "ARVM_IT_DOCKER_IMAGE")
	b := integrationBackend(t, "runc")
	const name = "arvm-it-without-bash"
	if output, err := exec.Command("docker", "run", "-d", "--rm", "--name", name, "alpine", "sleep", "300").CombinedOutput(); err != nil {
		t.Fatalf("docker run: %v, output: %s", err, output)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })

	words, err := b.Command(name, shell.Open, false)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(words[0], words[1:]...)
	cmd.Stdin = strings.NewReader("echo $0; command -v bash || echo without bash\n")
	if output, err := cmd.CombinedOutput(); err != nil || string(output) != "sh\nwithout bash\n" {
		t.Errorf("Expected sh, got %q, %v", output, err)
	}
}

func TestIntegrationKata(t *testing.T) {
	image := backendtest.RequireEnv(t, "ARVM_IT_DOCKER_KATA_IMAGE")
	runtime := os.Getenv("ARVM_IT_DOCKER_KATA_RUNTIME")
	if runtime == "" {
		runtime = "kata"
	}
	b := integrationBackend(t, runtime)

	name := "arvm-it-kata"
	spec := types.InstanceSpec{Name: name, Image: image, CPUs: 2, MemoryMB: 2048, PidsLimit: 200, ShmMB: 256}
	backendtest.Lifecycle(t, b, backendtest.Options{
		Spec:         spec,
		CheckNetwork: true,
		CheckLogs:    true,
		AfterReady: func(t *testing.T) {
			// The container runs in a VM with its own kernel
			output, err := exec.Command("uname", "-r").Output()
			if err != nil {
				t.Fatalf("uname: %v", err)
			}
			host := strings.TrimSpace(string(output))
			if guest := backendtest.MustExec(t, b, name, "uname", "-r"); guest == host {
				t.Errorf("Expected a guest kernel, got the host's %s", host)
			}

			// Kata supports other hypervisors, so check which one is used
			if err := exec.Command("pgrep", "-f", "^/opt/kata/bin/qemu-system").Run(); err != nil {
				t.Errorf("Expected a QEMU process on the host: %v", err)
			}

			// Kata accepts both limits, but does not apply them. The docs say so
			t.Logf("/dev/shm: %s", backendtest.MustExec(t, b, name, "df", "-m", "/dev/shm"))
			t.Logf("Most processes: %s", backendtest.MustExec(t, b, name, "sh", "-c", "cat /sys/fs/cgroup/pids.max || true"))
			backendtest.CheckUsage(t, b, name, true)
		},
	})
}

// A container from an image of a runner has the runner's mark, but another name.
func TestIntegrationMark(t *testing.T) {
	image := backendtest.RequireEnv(t, "ARVM_IT_DOCKER_IMAGE")
	b := integrationBackend(t, "runc")
	docker := func(args ...string) {
		t.Helper()
		if output, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
			t.Fatalf("docker %q: %v, output: %s", args, err, output)
		}
	}
	const name, copied, copiedImage = "arvm-it-mark", "arvm-it-web", "arvm-it-copy"
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", "-v", name, copied).Run()
		_ = exec.Command("docker", "rmi", copiedImage).Run()
	})
	if _, err := b.Create(t.Context(), types.InstanceSpec{Name: name, Image: image, Server: backendtest.ServerID}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	docker("commit", name, copiedImage)
	docker("run", "-d", "--name", copied, "--entrypoint", "sleep", copiedImage, "300")

	const mark = backendtest.ServerID + "/" + name
	backendtest.CheckMark(t, b, name, mark)
	web := backendtest.CheckMark(t, b, copied, mark)
	if err := b.Delete(t.Context(), web.ID, true); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := b.Get(t.Context(), web.ID); !errors.Is(err, types.ErrInstanceNotFound) {
		t.Errorf("Expected the copy to be gone, got %v", err)
	}
	backendtest.CheckMark(t, b, name, mark)
}
