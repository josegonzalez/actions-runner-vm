// Package docker implements the Docker backend, which runs runners as
// containers using a runtime that supports nested containers such as Sysbox.
package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/cli"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/naming"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// DefaultRuntime is the container runtime used when none is configured.
const DefaultRuntime = "sysbox-runc"

var runtimeSetting = types.BackendSetting{
	Name:        "runtime",
	Description: "Container runtime, which must support nested containers, such as Sysbox or Kata Containers.",
	Default:     DefaultRuntime,
}

// Settings are the backend settings that the configuration can contain.
var Settings = []types.BackendSetting{runtimeSetting}

// Backend implements the Docker backend using the docker CLI.
type Backend struct {
	name    string
	host    string
	runtime string
	cfg     config.BackendConfig
	log     *logging.Logger
}

// New creates a new Docker backend.
func New(cfg config.BackendConfig, log *logging.Logger) (*Backend, error) {
	return &Backend{
		name:    cfg.Name,
		host:    cfg.Remote,
		runtime: runtimeSetting.Get(cfg.Settings),
		cfg:     cfg,
		log:     log,
	}, nil
}

func (b *Backend) Type() types.BackendType {
	return types.BackendDocker
}

func (b *Backend) Name() string {
	return b.name
}

// InstanceSettings returns the instance settings that the backend applies.
// disk_gb is missing because Docker can only limit a container's disk with some
// storage drivers, and fails to create it with the others.
func (b *Backend) InstanceSettings() []types.InstanceSetting {
	return []types.InstanceSetting{types.SettingCPUs, types.SettingMemoryMB, types.SettingNetwork, types.SettingPidsLimit, types.SettingShmMB}
}

func (b *Backend) dockerArgs(args ...string) []string {
	if b.host != "" {
		return append([]string{"-H", b.host}, args...)
	}
	return args
}

func (b *Backend) dockerCmd(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "docker", b.dockerArgs(args...)...)
}

// OnThisHost reports whether the client uses a socket of this host. A context or
// DOCKER_HOST can choose another server, also without a remote.
func (b *Backend) OnThisHost(ctx context.Context) bool {
	cmd := b.dockerCmd(ctx, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
	host, err := cli.Output(ctx, cmd, cli.ShortAnswer)
	return err == nil && strings.HasPrefix(string(host), "unix://")
}

func (b *Backend) Initialize(ctx context.Context) error {
	cmd := b.dockerCmd(ctx, "info", "--format", "{{json .Runtimes}}")
	output, err := cli.Output(ctx, cmd, cli.ShortAnswer)
	if err != nil {
		return fmt.Errorf("docker not available: %w", err)
	}

	var runtimes map[string]json.RawMessage
	if err := json.Unmarshal(output, &runtimes); err != nil {
		return fmt.Errorf("failed to parse docker runtimes: %w", err)
	}
	if _, ok := runtimes[b.runtime]; !ok {
		return fmt.Errorf("docker runtime %s is not installed", b.runtime)
	}

	b.log.Info().Str("host", b.host).Str("runtime", b.runtime).Msg("Docker initialized")
	return nil
}

// Find returns an error if a pool cannot use a network.
func (b *Backend) Find(ctx context.Context, _ types.InstanceSetting, name string) error {
	// Docker accepts this for a container, but has no network with the name
	if name == "default" {
		return nil
	}
	_, err := cli.Output(ctx, b.dockerCmd(ctx, "network", "inspect", "--format", "{{.Name}}", name), cli.ShortAnswer)
	return withStderr(err)
}

// withStderr adds what a command printed to stderr to its error.
func withStderr(err error) error {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exitErr.Stderr)))
	}
	return err
}

// markLabel is the label with the mark of the server that created a container.
const markLabel = "arvm.server"

// runArgs builds the docker run arguments for an instance.
func (b *Backend) runArgs(spec types.InstanceSpec) []string {
	args := []string{"run", "-d", "--name", spec.Name, "--hostname", spec.Name, "--runtime", b.runtime}

	// Add resource limits
	if spec.CPUs > 0 {
		args = append(args, "--cpus", fmt.Sprintf("%d", spec.CPUs))
	}
	if spec.MemoryMB > 0 {
		args = append(args, "--memory", fmt.Sprintf("%dm", spec.MemoryMB))
	}
	if spec.Network != "" {
		args = append(args, "--network", spec.Network)
	}
	if spec.PidsLimit > 0 {
		args = append(args, "--pids-limit", fmt.Sprintf("%d", spec.PidsLimit))
	}
	if spec.ShmMB > 0 {
		args = append(args, "--shm-size", fmt.Sprintf("%dm", spec.ShmMB))
	}

	if mark := naming.Mark(spec.Server, spec.Name); mark != "" {
		args = append(args, "--label", markLabel+"="+mark)
	}

	// Keep the image entrypoint so its init and inner dockerd start
	return append(args, spec.Image)
}

func (b *Backend) Create(ctx context.Context, spec types.InstanceSpec) (*types.Instance, error) {
	b.log.Info().Str("name", spec.Name).Str("image", spec.Image).Msg("Creating Docker container")

	cmd := b.dockerCmd(ctx, b.runArgs(spec)...)
	output, err := cli.CombinedOutput(ctx, cmd)
	if err != nil {
		return nil, fmt.Errorf("failed to create container: %w, output: %s", err, string(output))
	}

	return b.Get(ctx, spec.Name)
}

type dockerContainer struct {
	Name    string    `json:"Name"`
	Created time.Time `json:"Created"`
	State   struct {
		Status    string    `json:"Status"`
		StartedAt time.Time `json:"StartedAt"`
		ExitCode  int       `json:"ExitCode"`
		OOMKilled bool      `json:"OOMKilled"`
	} `json:"State"`
	NetworkSettings struct {
		// IPAddress is only set by Docker versions before 29
		IPAddress string `json:"IPAddress"`
		Networks  map[string]struct {
			IPAddress string `json:"IPAddress"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

// ipAddress returns the container's first address by network name.
func (c dockerContainer) ipAddress() string {
	names := make([]string, 0, len(c.NetworkSettings.Networks))
	for name := range c.NetworkSettings.Networks {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if ip := c.NetworkSettings.Networks[name].IPAddress; ip != "" {
			return ip
		}
	}
	return c.NetworkSettings.IPAddress
}

func parseInspect(output []byte) (*types.Instance, error) {
	var containers []dockerContainer
	if err := json.Unmarshal(output, &containers); err != nil {
		return nil, fmt.Errorf("failed to parse container: %w", err)
	}
	if len(containers) == 0 {
		return nil, types.ErrInstanceNotFound
	}

	c := containers[0]
	status := types.StatusStopped
	switch c.State.Status {
	case "running":
		status = types.StatusRunning
	case "created", "restarting":
		status = types.StatusStarting
	case "removing":
		status = types.StatusStopping
	}

	name := strings.TrimPrefix(c.Name, "/")
	instance := &types.Instance{
		ID:         name,
		Name:       name,
		Status:     status,
		IPAddress:  c.ipAddress(),
		CreatedAt:  c.Created,
		StartedAt:  c.State.StartedAt,
		BackendRef: name,
	}
	// A paused container has the exit code 0 too, and one that runs can already have
	// lost a process for lack of memory
	if c.State.Status == "exited" || c.State.Status == "dead" {
		instance.ExitCode, instance.OutOfMemory = &c.State.ExitCode, c.State.OOMKilled
	}
	return instance, nil
}

func (b *Backend) Get(ctx context.Context, id string) (*types.Instance, error) {
	cmd := b.dockerCmd(ctx, "inspect", "--type", "container", id)
	output, err := cli.Output(ctx, cmd, cli.InstanceAnswer)
	if err != nil {
		// Docker exits with 1 for every error, so only its message tells a missing
		// container from a host that does not answer
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && strings.Contains(strings.ToLower(string(exitErr.Stderr)), "no such container") {
			return nil, fmt.Errorf("%w: %s", types.ErrInstanceNotFound, id)
		}
		return nil, fmt.Errorf("failed to get container: %w", err)
	}
	return parseInspect(output)
}

// listFormat prints a line of JSON for each container. .Labels is no alternative to .Label,
// since it joins all of them with commas.
const listFormat = `{"id":{{json .ID}},"names":{{json .Names}},"mark":{{json (.Label "` + markLabel + `")}},"created":{{json .CreatedAt}}}`

// List returns containers with their full ID, so that Delete cannot hit another one that
// got the name later.
func (b *Backend) List(ctx context.Context) ([]types.ListedInstance, error) {
	output, err := cli.Output(ctx, b.dockerCmd(ctx, "ps", "--all", "--no-trunc", "--format", listFormat), cli.ListAnswer)
	if err != nil {
		return nil, fmt.Errorf("failed to list containers: %w", withStderr(err))
	}
	return parseContainers(output)
}

// parseContainers reads what docker ps prints with listFormat.
func parseContainers(output []byte) ([]types.ListedInstance, error) {
	var instances []types.ListedInstance
	for decoder := json.NewDecoder(bytes.NewReader(output)); ; {
		var c struct {
			ID      string `json:"id"`
			Names   string `json:"names"`
			Mark    string `json:"mark"`
			Created string `json:"created"`
		}
		if err := decoder.Decode(&c); errors.Is(err, io.EOF) {
			return instances, nil
		} else if err != nil {
			return nil, fmt.Errorf("failed to parse container list: %w", err)
		}
		created, err := parseCreated(c.Created)
		if err != nil || c.ID == "" {
			return nil, fmt.Errorf("failed to parse container list: unexpected container %q created %q", c.ID, c.Created)
		}
		// A link of another container adds a name such as other/alias
		name := c.Names
		for _, n := range strings.Split(c.Names, ",") {
			if !strings.Contains(n, "/") {
				name = n
				break
			}
		}
		instances = append(instances, types.ListedInstance{ID: c.ID, Name: name, Mark: c.Mark, CreatedAt: created})
	}
}

// parseCreated reads a time that Go printed, such as 2026-12-23 14:05:06 +0530 IST. The
// name of the zone is left out, since not every one can be parsed.
func parseCreated(s string) (time.Time, error) {
	fields := strings.Fields(s)
	return time.Parse("2006-01-02 15:04:05 -0700", strings.Join(fields[:min(3, len(fields))], " "))
}

func (b *Backend) Delete(ctx context.Context, id string, force bool) error {
	b.log.Info().Str("name", id).Bool("force", force).Msg("Deleting Docker container")

	// Anonymous volumes hold what the runner's job stored, so they go too
	args := []string{"rm", "-v", id}
	if force {
		args = []string{"rm", "-f", "-v", id}
	}

	cmd := b.dockerCmd(ctx, args...)
	output, err := cli.CombinedOutput(ctx, cmd)
	if err != nil {
		return fmt.Errorf("failed to delete container: %w, output: %s", err, string(output))
	}
	return nil
}

func (b *Backend) Start(ctx context.Context, id string) error {
	cmd := b.dockerCmd(ctx, "start", id)
	output, err := cli.CombinedOutput(ctx, cmd)
	if err != nil {
		return fmt.Errorf("failed to start container: %w, output: %s", err, string(output))
	}
	return nil
}

func (b *Backend) Stop(ctx context.Context, id string, force bool) error {
	args := []string{"stop", id}
	if force {
		args = []string{"kill", id}
	}

	cmd := b.dockerCmd(ctx, args...)
	output, err := cli.CombinedOutput(ctx, cmd)
	if err != nil {
		return fmt.Errorf("failed to stop container: %w, output: %s", err, string(output))
	}
	return nil
}

func (b *Backend) Exec(ctx context.Context, id string, cmdArgs []string, stdin io.Reader) (*types.ExecResult, error) {
	return Run(ctx, func(args ...string) *exec.Cmd { return b.dockerCmd(ctx, args...) }, id, cmdArgs, stdin)
}

// nullScript runs its arguments as a command that reads /dev/null. A job can have removed or
// replaced that file. The command still has to run then: command keeps sh from ending if it
// cannot open the file.
const nullScript = `[ -c /dev/null ] && command exec </dev/null; exec "$@"`

// Run runs a command in a container. docker returns a docker command with these arguments,
// created with ctx.
//
// The end of an empty input can get lost, and the command then waits for it forever. So
// without input, the command reads /dev/null, and docker gets an input that only ends after
// docker. With the older Go runtime of Kata Containers, output would be lost after the end.
// The line break keeps the input from being empty if docker is stopped. Without -i, the
// command could reach the /dev/null of the Docker host.
func Run(ctx context.Context, docker func(args ...string) *exec.Cmd, id string, cmd []string, stdin io.Reader) (*types.ExecResult, error) {
	args := []string{"exec", "-i", id}
	if sized, ok := stdin.(interface{ Len() int }); stdin == nil || ok && sized.Len() == 0 {
		r, w, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		defer func() { _, _ = r.Close(), w.Close() }()
		if _, err := w.WriteString("\n"); err != nil {
			return nil, err
		}
		stdin, args = r, append(args, "sh", "-c", nullScript, "sh")
	}
	return cli.Run(ctx, docker(append(args, cmd...)...), stdin)
}

// Command returns the docker command that runs another one for a person.
func (b *Backend) Command(id string, cmdArgs []string, terminal bool) ([]string, error) {
	options := "-i"
	if terminal {
		options = "-it"
	}
	return append([]string{"docker"}, b.dockerArgs(append([]string{"exec", options, id}, cmdArgs...)...)...), nil
}

// readyCommand checks that the container is ready. Images that ship Docker,
// such as Sysbox images, are ready once the inner daemon answers; others,
// such as Kata containers, as soon as they run.
func readyCommand() []string {
	return []string{"sh", "-c", "command -v docker >/dev/null 2>&1 || exit 0; docker info >/dev/null 2>&1"}
}

func (b *Backend) WaitForReady(ctx context.Context, id string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		instance, err := b.Get(ctx, id)
		if err == nil && instance.Status == types.StatusRunning {
			// Wait for the inner Docker daemon to be ready, if the image has one
			result, err := b.Exec(ctx, id, readyCommand(), nil)
			if err == nil && result.ExitCode == 0 {
				return nil
			}
		}

		time.Sleep(time.Second)
	}

	return fmt.Errorf("timeout waiting for container to be ready")
}

func (b *Backend) GetLogs(ctx context.Context, id string, since time.Time) (io.ReadCloser, error) {
	args := []string{"logs"}
	if !since.IsZero() {
		args = append(args, "--since", since.Format(time.RFC3339))
	}
	args = append(args, id)

	cmd := b.dockerCmd(ctx, args...)
	logs, err := cli.Logs(ctx, cmd)
	if err != nil {
		return nil, fmt.Errorf("failed to get container logs: %w", err)
	}
	return logs, nil
}

func (b *Backend) CopyFile(ctx context.Context, id string, src io.Reader, dst string, mode int) error {
	content, err := io.ReadAll(src)
	if err != nil {
		return fmt.Errorf("failed to read source: %w", err)
	}

	// Write content via exec
	result, err := b.Exec(ctx, id, []string{"sh", "-c", `cat >"$1" && chmod "$2" "$1"`, "sh", dst, fmt.Sprintf("%o", mode)}, bytes.NewReader(content))
	if err == nil && result.ExitCode != 0 {
		err = fmt.Errorf("exit code %d: %s", result.ExitCode, strings.TrimSpace(result.Stderr))
	}
	if err != nil {
		return fmt.Errorf("failed to copy file: %w", err)
	}
	return nil
}
