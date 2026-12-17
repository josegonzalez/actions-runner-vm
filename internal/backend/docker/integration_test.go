//go:build integration && linux

package docker

// Integration tests create real Docker containers. They need a Docker daemon
// with the runtime installed and:
//
//	ARVM_IT_DOCKER_IMAGE    image with an init and Docker, e.g. nestybox/ubuntu-jammy-systemd-docker
//	ARVM_IT_DOCKER_RUNTIME  container runtime (optional, default sysbox-runc)

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/backendtest"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func TestIntegrationContainer(t *testing.T) {
	image := backendtest.RequireEnv(t, "ARVM_IT_DOCKER_IMAGE")
	settings := map[string]string{}
	if runtime := os.Getenv("ARVM_IT_DOCKER_RUNTIME"); runtime != "" {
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

	name := "arvm-it-docker"
	backendtest.Lifecycle(t, b, backendtest.Options{
		Spec:         types.InstanceSpec{Name: name, Image: image, CPUs: 2, MemoryMB: 2048},
		CheckNetwork: true,
		CheckLogs:    true,
		AfterReady: func(t *testing.T) {
			// The inner Docker daemon can run containers
			backendtest.MustExec(t, b, name, "docker", "run", "--rm", "hello-world")
		},
	})
}
