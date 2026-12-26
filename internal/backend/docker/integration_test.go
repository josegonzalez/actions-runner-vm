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
	backendtest.Lifecycle(t, b, backendtest.Options{
		Spec:         types.InstanceSpec{Name: name, Image: image, CPUs: 2, MemoryMB: 2048},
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
			backendtest.CheckUsage(t, b, name, true)
		},
	})
}
