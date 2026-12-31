// Package incus implements the Incus VM and Container backends.
package incus

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/cli"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/lxc"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// Backend implements the Incus backend.
type Backend struct {
	name        string
	backendType types.BackendType
	remote      string
	project     string
	cfg         config.BackendConfig
	log         *logging.Logger
}

// NewVM creates a new Incus VM backend.
func NewVM(cfg config.BackendConfig, log *logging.Logger) (*Backend, error) {
	return &Backend{
		name:        cfg.Name,
		backendType: types.BackendIncusVM,
		remote:      cfg.Remote,
		project:     cfg.Project,
		cfg:         cfg,
		log:         log,
	}, nil
}

// NewContainer creates a new Incus Container backend.
func NewContainer(cfg config.BackendConfig, log *logging.Logger) (*Backend, error) {
	return &Backend{
		name:        cfg.Name,
		backendType: types.BackendIncusContainer,
		remote:      cfg.Remote,
		project:     cfg.Project,
		cfg:         cfg,
		log:         log,
	}, nil
}

func (b *Backend) Type() types.BackendType {
	return b.backendType
}

func (b *Backend) Name() string {
	return b.name
}

// InstanceSettings returns the instance settings that the backend applies.
func (b *Backend) InstanceSettings() []types.InstanceSetting {
	return []types.InstanceSetting{types.SettingCPUs, types.SettingMemoryMB, types.SettingDiskGB, types.SettingUserData,
		types.SettingDiskMBPerSecond, types.SettingNetworkMbitPerSecond, types.SettingNetwork, types.SettingProfiles}
}

func (b *Backend) incusArgs(args ...string) []string {
	if b.project != "" {
		return append([]string{"--project", b.project}, args...)
	}
	return args
}

func (b *Backend) incusCmd(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "incus", b.incusArgs(args...)...)
}

// instanceName qualifies an instance name with the configured remote.
func (b *Backend) instanceName(name string) string {
	if b.remote != "" {
		return b.remote + ":" + name
	}
	return name
}

// OnThisHost reports whether the instances are on the server of this host.
func (b *Backend) OnThisHost(ctx context.Context) bool { return lxc.IsLocal(ctx, b.incusCmd, b.remote) }

func (b *Backend) Initialize(ctx context.Context) error {
	if err := lxc.CheckAccess(ctx, b.incusCmd, b.remote, b.project); err != nil {
		return fmt.Errorf("incus not available: %w", err)
	}

	args := []string{"version"}
	if b.remote != "" {
		args = append(args, b.remote+":")
	}
	cmd := b.incusCmd(ctx, args...)
	output, err := cli.CombinedOutput(ctx, cmd)
	if err != nil {
		b.log.Warn().Err(err).Msg("Failed to get the version of Incus")
	}
	b.log.Info().Str("version", strings.TrimSpace(string(output))).Msg("Incus initialized")
	return nil
}

// Check is Initialize, but keeps the client from creating its configuration.
func (b *Backend) Check(ctx context.Context) error {
	command, remove := b.withoutConfig()
	defer remove()
	if err := lxc.CheckAccess(ctx, command, b.remote, b.project); err != nil {
		return fmt.Errorf("incus not available: %w", err)
	}
	return nil
}

// Find returns an error if a pool cannot use a network or a profile. Like Check, it
// keeps the client from creating its configuration.
func (b *Backend) Find(ctx context.Context, setting types.InstanceSetting, name string) error {
	command, remove := b.withoutConfig()
	defer remove()
	return lxc.Find(ctx, command, b.remote, setting, name)
}

// withoutConfig returns a variant of incusCmd that does not create a configuration, and
// a function that cleans up.
func (b *Backend) withoutConfig() (command func(ctx context.Context, args ...string) *exec.Cmd, remove func()) {
	env, remove := envWithoutConfig()
	return func(ctx context.Context, args ...string) *exec.Cmd {
		cmd := b.incusCmd(ctx, args...)
		cmd.Env = env
		return cmd
	}, remove
}

// envWithoutConfig returns an environment in which the client does not create a
// configuration for a user that has none, and a function that cleans up.
func envWithoutConfig() (env []string, remove func()) {
	env, remove = os.Environ(), func() {}
	dir := os.Getenv("INCUS_CONF")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return env, remove
		}
		dir = filepath.Join(home, ".config", "incus")
	}
	if _, err := os.Stat(filepath.Join(dir, "config.yml")); !errors.Is(err, fs.ErrNotExist) {
		return env, remove
	}
	tmp, err := os.MkdirTemp("", "arvm-incus-")
	if err != nil {
		return env, remove
	}
	// The client keeps its cache in the home directory
	return append(env, "HOME="+tmp, "INCUS_CONF="+tmp), func() { _ = os.RemoveAll(tmp) }
}

func (b *Backend) Create(ctx context.Context, spec types.InstanceSpec) (*types.Instance, error) {
	b.log.Info().Str("name", spec.Name).Str("image", spec.Image).Msg("Creating Incus instance")

	launchConfig, err := lxc.LaunchConfig(spec)
	if err != nil {
		return nil, err
	}

	cmd := b.incusCmd(ctx, b.launchArgs(spec)...)
	cmd.Stdin = launchConfig
	output, err := cli.CombinedOutput(ctx, cmd)
	if err != nil {
		return nil, lxc.LaunchError(err, output, spec)
	}
	if err := lxc.WaitForUserData(ctx, b.Exec, spec); err != nil {
		return nil, err
	}

	return b.Get(ctx, spec.Name)
}

// launchArgs builds the incus launch arguments for an instance.
func (b *Backend) launchArgs(spec types.InstanceSpec) []string {
	args := []string{"launch", spec.Image, b.instanceName(spec.Name)}

	// Add VM flag if this is a VM backend
	if b.backendType == types.BackendIncusVM {
		args = append(args, "--vm")
	}
	args = append(args, lxc.ResourceArgs(spec)...)

	// Add resource limits
	if spec.CPUs > 0 {
		args = append(args, "-c", fmt.Sprintf("limits.cpu=%d", spec.CPUs))
	}
	if spec.MemoryMB > 0 {
		args = append(args, "-c", fmt.Sprintf("limits.memory=%dMiB", spec.MemoryMB))
	}
	args = append(args, lxc.DeviceArgs(spec)...)

	// Allow nested containers, VMs nest natively and reject these keys
	if spec.Nested && b.backendType == types.BackendIncusContainer {
		args = append(args,
			"-c", "security.nesting=true",
			"-c", "security.syscalls.intercept.mknod=true",
			"-c", "security.syscalls.intercept.setxattr=true",
		)
	}

	// Pass backend settings through as instance config, overriding the above
	args = append(args, lxc.SettingsArgs(b.cfg.Settings)...)
	return append(args, lxc.MarkArgs(spec)...)
}

func (b *Backend) Get(ctx context.Context, id string) (*types.Instance, error) {
	cmd := b.incusCmd(ctx, "list", b.instanceName(id), "--format", "json")
	output, err := cli.Output(ctx, cmd, cli.InstanceAnswer)
	if err != nil {
		return nil, fmt.Errorf("failed to get instance: %w", err)
	}

	return lxc.ParseList(output, id)
}

// List returns containers and VMs, whatever the type of the backend is.
func (b *Backend) List(ctx context.Context) ([]types.ListedInstance, error) {
	return lxc.List(ctx, b.incusCmd, b.remote)
}

func (b *Backend) Delete(ctx context.Context, id string, force bool) error {
	b.log.Info().Str("name", id).Bool("force", force).Msg("Deleting Incus instance")

	args := []string{"delete", b.instanceName(id)}
	if force {
		args = append(args, "--force")
	}

	cmd := b.incusCmd(ctx, args...)
	output, err := cli.CombinedOutput(ctx, cmd)
	if err != nil {
		return fmt.Errorf("failed to delete instance: %w, output: %s", err, cli.Printable(output))
	}
	return nil
}

func (b *Backend) Start(ctx context.Context, id string) error {
	cmd := b.incusCmd(ctx, "start", b.instanceName(id))
	output, err := cli.CombinedOutput(ctx, cmd)
	if err != nil {
		return fmt.Errorf("failed to start instance: %w, output: %s", err, cli.Printable(output))
	}
	return nil
}

func (b *Backend) Stop(ctx context.Context, id string, force bool) error {
	args := []string{"stop", b.instanceName(id)}
	if force {
		args = append(args, "--force")
	}

	cmd := b.incusCmd(ctx, args...)
	output, err := cli.CombinedOutput(ctx, cmd)
	if err != nil {
		return fmt.Errorf("failed to stop instance: %w, output: %s", err, cli.Printable(output))
	}
	return nil
}

func (b *Backend) Exec(ctx context.Context, id string, cmdArgs []string, stdin io.Reader) (*types.ExecResult, error) {
	args := append([]string{"exec", b.instanceName(id), "--"}, cmdArgs...)
	cmd := b.incusCmd(ctx, args...)
	return cli.Run(ctx, cmd, stdin)
}

// Command returns the incus command that runs another one for a person.
func (b *Backend) Command(id string, cmdArgs []string, terminal bool) ([]string, error) {
	args := []string{"exec", b.instanceName(id)}
	if terminal {
		args = append(args, "-t")
	}
	args = append(append(args, "--"), cmdArgs...)
	return append([]string{"incus"}, b.incusArgs(args...)...), nil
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
		if err != nil {
			time.Sleep(time.Second)
			continue
		}

		if instance.Status == types.StatusRunning {
			result, err := b.Exec(ctx, id, lxc.ReadyCommand(), nil)
			if err == nil && result.ExitCode == 0 {
				return nil
			}
		}

		time.Sleep(time.Second)
	}

	return fmt.Errorf("timeout waiting for instance to be ready")
}

func (b *Backend) GetLogs(ctx context.Context, id string, since time.Time) (io.ReadCloser, error) {
	// Get console log
	cmd := b.incusCmd(ctx, "console", b.instanceName(id), "--show-log")
	logs, err := cli.Logs(ctx, cmd)
	if err != nil {
		return nil, fmt.Errorf("failed to get console log: %w", err)
	}
	return logs, nil
}

func (b *Backend) CopyFile(ctx context.Context, id string, src io.Reader, dst string, mode int) error {
	content, err := io.ReadAll(src)
	if err != nil {
		return fmt.Errorf("failed to read source: %w", err)
	}

	// Write content via exec
	args := []string{"exec", b.instanceName(id), "--", "sh", "-c", fmt.Sprintf("cat > %s && chmod %o %s", dst, mode, dst)}
	cmd := b.incusCmd(ctx, args...)
	cmd.Stdin = bytes.NewReader(content)

	output, err := cli.CombinedOutput(ctx, cmd)
	if err != nil {
		return fmt.Errorf("failed to copy file: %w, output: %s", err, string(output))
	}
	return nil
}
