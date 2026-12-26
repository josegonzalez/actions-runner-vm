package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// dockerConfigPath is the configuration of the Docker daemon in an instance.
const dockerConfigPath = "/etc/docker/daemon.json"

const (
	noDockerText = "The instance has no Docker, so instance.docker_mirror has no effect.\n"
	noMirrorText = "Docker does not use the registry mirror of instance.docker_mirror, so it gets images from Docker Hub.\n"
)

// readDockerConfigScript prints whether the instance has Docker in the first line, and
// then the configuration of the daemon, if there is one.
const readDockerConfigScript = `#!/bin/bash
if command -v docker >/dev/null 2>&1 || command -v dockerd >/dev/null 2>&1; then echo docker; else echo none; fi
if [ -e ` + dockerConfigPath + ` ]; then cat ` + dockerConfigPath + `; fi
`

// writeDockerConfigScript writes its input to the configuration of the daemon. It keeps
// the file's mode, and a link in place of the file. It reads everything first, since a
// daemon that starts meanwhile could read a part of the file otherwise.
const writeDockerConfigScript = `#!/bin/bash
set -e
CONTENT="$(cat)"
[ -n "$CONTENT" ] || { echo "got no content for ` + dockerConfigPath + `" >&2; exit 1; }
mkdir -p /etc/docker
printf '%s\n' "$CONTENT" >` + dockerConfigPath + `
`

// findDockerdScript prints the ID of the instance's Docker daemon, if one runs. It does
// not use its PID file, which can be from the image and name another process, and which
// a daemon only writes after it has read its configuration. Daemons in containers of the
// instance are in another PID namespace. Not every image has ps. With the argument
// "reload", the daemon reads its configuration again.
const findDockerdScript = `#!/bin/bash
NAMESPACE="$(readlink /proc/self/ns/pid)"
for DIR in /proc/[0-9]*; do
  COMMAND=
  { read -r COMMAND <"$DIR/comm"; } 2>/dev/null
  if [ "$COMMAND" != dockerd ] || [ "$(readlink "$DIR/ns/pid")" != "$NAMESPACE" ]; then continue; fi
  echo "${DIR##*/}"
  if [ "$1" = reload ]; then kill -HUP "${DIR##*/}"; fi
  exit
done
`

// dockerMirrorsScript prints the mirrors that the Docker daemon uses as JSON.
const dockerMirrorsScript = `docker info --format '{{json .RegistryConfig.Mirrors}}'`

// setDockerMirror makes a mirror the only one in the configuration of Docker and keeps
// the rest of it. nested means that Docker will be installed if it is missing.
// Otherwise, an instance without Docker stays as it is, and the result is false.
func (m *Manager) setDockerMirror(ctx context.Context, b types.Backend, instanceID, mirror string, nested bool, logOutput func(output string)) (bool, error) {
	output, err := execDocker(ctx, b, instanceID, nil, readDockerConfigScript)
	if err != nil {
		return false, fmt.Errorf("failed to read %s: %w", dockerConfigPath, err)
	}
	docker, current, _ := strings.Cut(output, "\n")
	if docker != "docker" && !nested {
		logOutput(noDockerText)
		return false, nil
	}
	changed, err := withMirror([]byte(current), mirror)
	if err != nil {
		return false, err
	}
	if _, err := execDocker(ctx, b, instanceID, bytes.NewReader(changed), writeDockerConfigScript); err != nil {
		return false, fmt.Errorf("failed to write %s: %w", dockerConfigPath, err)
	}
	return true, nil
}

// withMirror returns a configuration of the Docker daemon with a mirror. The error does
// not have the configuration, which can contain a password for a proxy.
func withMirror(current []byte, mirror string) ([]byte, error) {
	settings := map[string]json.RawMessage{}
	// Docker accepts both an empty file and a byte order mark
	current = bytes.TrimSpace(bytes.TrimPrefix(current, []byte("\ufeff")))
	if len(current) > 0 {
		if err := json.Unmarshal(current, &settings); err != nil || settings == nil {
			return nil, fmt.Errorf("%s of the instance is not a valid JSON object", dockerConfigPath)
		}
	}
	mirrors, err := json.Marshal([]string{mirror})
	if err != nil {
		return nil, err
	}
	settings["registry-mirrors"] = mirrors
	return json.MarshalIndent(settings, "", "  ")
}

// applyDockerMirror makes a Docker daemon that already runs use the mirror in its
// configuration. One that starts later reads it then. strict is for bases, whose clones
// would all lack the mirror.
func (m *Manager) applyDockerMirror(ctx context.Context, b types.Backend, instanceID, mirror string, strict bool, logOutput func(output string)) error {
	pid, err := execDocker(ctx, b, instanceID, nil, findDockerdScript)
	if err != nil {
		return fmt.Errorf("failed to look for the Docker daemon: %w", err)
	}
	if strings.TrimSpace(pid) == "" {
		return nil
	}
	// The signal would end a daemon that is still starting
	if err := m.bases.waitForDocker(ctx, b, instanceID); err != nil {
		return err
	}
	reloadCtx, cancel := context.WithTimeout(ctx, m.bases.limits.reload)
	defer cancel()
	if usesMirror(reloadCtx, b, instanceID, mirror) {
		return nil
	}
	_, reloadErr := execDocker(reloadCtx, b, instanceID, nil, findDockerdScript, "reload")
	for reloadErr == nil {
		if usesMirror(reloadCtx, b, instanceID, mirror) {
			return nil
		}
		select {
		case <-reloadCtx.Done():
			reloadErr = reloadCtx.Err()
		case <-time.After(m.bases.limits.poll):
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if strict {
		return errors.New("docker does not use the registry mirror of instance.docker_mirror")
	}
	logOutput(noMirrorText)
	return nil
}

// usesMirror returns whether a mirror is the only one that the Docker daemon uses.
func usesMirror(ctx context.Context, b types.Backend, instanceID, mirror string) bool {
	output, err := execDocker(ctx, b, instanceID, nil, dockerMirrorsScript)
	if err != nil {
		return false
	}
	var mirrors []string
	if err := json.Unmarshal([]byte(output), &mirrors); err != nil || len(mirrors) != 1 {
		return false
	}
	// Docker adds the slash
	return strings.TrimSuffix(mirrors[0], "/") == strings.TrimSuffix(mirror, "/")
}

// execDocker runs a script in an instance and returns its output.
func execDocker(ctx context.Context, b types.Backend, instanceID string, stdin io.Reader, script string, args ...string) (string, error) {
	cmd := []string{"bash", "-c", script}
	if len(args) > 0 {
		cmd = append(append(cmd, "docker"), args...)
	}
	result, err := b.Exec(ctx, instanceID, cmd, stdin)
	if err != nil {
		return "", err
	}
	if result.ExitCode != 0 {
		return "", fmt.Errorf("exit code %d: %s", result.ExitCode, strings.TrimSpace(result.Stderr))
	}
	return result.Stdout, nil
}
