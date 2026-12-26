//go:build integration

package runner

// This test uses a registry mirror in an instance with a real Docker daemon. It needs a
// Docker daemon with Sysbox, access to the internet, and:
//
//	ARVM_IT_DOCKER_IMAGE    image with an init and Docker, e.g. nestybox/ubuntu-jammy-systemd-docker
//	ARVM_IT_DOCKER_RUNTIME  runtime for it (default sysbox-runc)

import (
	"cmp"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
)

const itMirrorImage = "registry:3"

func TestIntegration_DockerMirror(t *testing.T) {
	image := os.Getenv("ARVM_IT_DOCKER_IMAGE")
	if image == "" {
		t.Skip("ARVM_IT_DOCKER_IMAGE is not set")
	}
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %v: %s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	const instance, registry = "arvm-it-mirror", "arvm-it-mirror-registry"
	hadImage := exec.Command("docker", "image", "inspect", itMirrorImage).Run() == nil
	remove := func() { _ = exec.Command("docker", "rm", "-f", "-v", instance, registry).Run() }
	remove()
	t.Cleanup(func() {
		remove()
		if !hadImage {
			_ = exec.Command("docker", "rmi", itMirrorImage).Run()
		}
	})

	docker("run", "-d", "--name", registry, "-e", "REGISTRY_PROXY_REMOTEURL=https://registry-1.docker.io", itMirrorImage)
	mirror := "http://" + docker("inspect", "-f", "{{.NetworkSettings.Networks.bridge.IPAddress}}", registry) + ":5000"
	docker("run", "-d", "--name", instance, "--runtime", cmp.Or(os.Getenv("ARVM_IT_DOCKER_RUNTIME"), "sysbox-runc"), image)

	c := itContainer{name: instance}
	m := &Manager{}
	m.bases = newBases(m, nil)
	set := func(mirror string) {
		t.Helper()
		log := ""
		has, err := m.setDockerMirror(t.Context(), c, instance, mirror, false, func(s string) { log += s })
		if err == nil {
			err = m.applyDockerMirror(t.Context(), c, instance, mirror, true, func(s string) { log += s })
		}
		if err != nil || !has || log != "" {
			t.Fatalf("Expected Docker to use the mirror, got %v, %v, %q\n%s", has, err, log, c.sh(t, "journalctl -u docker --no-pager | tail -n 30"))
		}
		// A daemon that had not started yet reads the file then
		if err := m.bases.waitForDocker(t.Context(), c, instance); err != nil {
			t.Fatal(err)
		}
		if !usesMirror(t.Context(), c, instance, mirror) {
			t.Fatalf("Expected Docker to use %s, got %s", mirror, c.sh(t, dockerMirrorsScript))
		}
	}
	daemon := func() string { return c.sh(t, findDockerdScript) }

	// The container accepts commands while its daemon starts
	set(mirror)
	first := daemon()
	if first == "" {
		t.Fatalf("Expected a daemon, got %s", c.sh(t, "id -u; ls -l /proc/self/ns/pid; for P in $(pidof dockerd); do cat /proc/$P/comm; ls -l /proc/$P/ns/pid; done; true"))
	}
	// The daemon that runs takes over another one, and keeps the other settings
	c.sh(t, `echo '{"features":{"buildkit":true}}' >/etc/docker/daemon.json`)
	set("http://192.0.2.1:5000")
	set(mirror)
	if got := daemon(); got != first {
		t.Errorf("Expected the daemon %s to run on, got %s", first, got)
	}
	if got := c.sh(t, "cat /etc/docker/daemon.json"); !strings.Contains(got, `"buildkit": true`) {
		t.Errorf("Expected the other settings to stay, got %s", got)
	}

	// A daemon that is starting is not ended by the signal
	c.sh(t, "systemctl restart --no-block docker")
	set("http://192.0.2.1:5000")
	set(mirror)
	if got := c.sh(t, "systemctl show -p NRestarts --value docker"); got != "0" {
		t.Errorf("Expected the daemon not to be ended, got %s restarts", got)
	}

	c.sh(t, "docker pull busybox:1.36")
	if logs := docker("logs", registry); !strings.Contains(logs, "/v2/library/busybox/") {
		t.Errorf("Expected the image from the mirror, got %s", logs)
	}
	// Docker Hub is used if the mirror does not answer
	docker("stop", "-t", "1", registry)
	start := time.Now()
	c.sh(t, "docker pull busybox:1.35")
	t.Logf("Without the mirror, the pull took %s", time.Since(start).Round(time.Second))

	// The whole step, with the installation of Docker, which is there already
	log := ""
	cmd := software{install: "true"}
	if err := m.installRunner(t.Context(), c, instance, cmd, config.RootUser, mirror, true, true, func(s string) { log += s }); err != nil {
		t.Errorf("Unexpected error: %v, log %q", err, log)
	}
}
