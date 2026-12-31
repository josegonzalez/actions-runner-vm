// Package lxd implements the LXD cluster backend.
package lxd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/cli"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/lxc"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// Backend implements the LXD cluster backend.
type Backend struct {
	name    string
	remote  string
	project string
	cfg     config.BackendConfig
	log     *logging.Logger
}

// New creates a new LXD backend.
func New(cfg config.BackendConfig, log *logging.Logger) (*Backend, error) {
	return &Backend{
		name:    cfg.Name,
		remote:  cfg.Remote,
		project: cfg.Project,
		cfg:     cfg,
		log:     log,
	}, nil
}

func (b *Backend) Type() types.BackendType {
	return types.BackendLXD
}

func (b *Backend) Name() string {
	return b.name
}

// InstanceSettings returns the instance settings that the backend applies.
func (b *Backend) InstanceSettings() []types.InstanceSetting {
	return []types.InstanceSetting{types.SettingCPUs, types.SettingMemoryMB, types.SettingDiskGB, types.SettingUserData,
		types.SettingDiskMBPerSecond, types.SettingNetworkMbitPerSecond, types.SettingNetwork, types.SettingProfiles}
}

func (b *Backend) lxcArgs(args ...string) []string {
	if b.project != "" {
		return append([]string{"--project", b.project}, args...)
	}
	return args
}

func (b *Backend) lxcCmd(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "lxc", b.lxcArgs(args...)...)
}

func (b *Backend) instanceName(name string) string {
	if b.remote != "" {
		return b.remote + ":" + name
	}
	return name
}

func (b *Backend) imageName(image string) string {
	// If image doesn't contain a remote, use the default
	if !strings.Contains(image, ":") {
		return "images:" + image
	}
	return image
}

// OnThisHost reports whether the instances are on the server of this host.
func (b *Backend) OnThisHost(ctx context.Context) bool { return lxc.IsLocal(ctx, b.lxcCmd, b.remote) }

func (b *Backend) Initialize(ctx context.Context) error {
	if err := lxc.CheckAccess(ctx, b.lxcCmd, b.remote, b.project); err != nil {
		return fmt.Errorf("lxd not available: %w", err)
	}

	args := []string{"version"}
	if b.remote != "" {
		args = append(args, b.remote+":")
	}
	output, err := cli.CombinedOutput(ctx, b.lxcCmd(ctx, args...))
	if err != nil {
		b.log.Warn().Err(err).Msg("Failed to get the version of LXD")
	}
	b.log.Info().Str("version", strings.TrimSpace(string(output))).Msg("LXD initialized")
	return nil
}

// Find returns an error if a pool cannot use a network or a profile.
func (b *Backend) Find(ctx context.Context, setting types.InstanceSetting, name string) error {
	return lxc.Find(ctx, b.lxcCmd, b.remote, setting, name)
}

func (b *Backend) Create(ctx context.Context, spec types.InstanceSpec) (*types.Instance, error) {
	b.log.Info().Str("name", spec.Name).Str("image", spec.Image).Msg("Creating LXD instance")

	launchConfig, err := lxc.LaunchConfig(spec)
	if err != nil {
		return nil, err
	}

	cmd := b.lxcCmd(ctx, b.launchArgs(spec)...)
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

// launchArgs builds the lxc launch arguments for an instance.
func (b *Backend) launchArgs(spec types.InstanceSpec) []string {
	args := []string{"launch", b.imageName(spec.Image), b.instanceName(spec.Name), "--vm"}
	args = append(args, lxc.ResourceArgs(spec)...)

	// Add resource limits
	if spec.CPUs > 0 {
		args = append(args, "-c", fmt.Sprintf("limits.cpu=%d", spec.CPUs))
	}
	if spec.MemoryMB > 0 {
		args = append(args, "-c", fmt.Sprintf("limits.memory=%dMiB", spec.MemoryMB))
	}
	args = append(args, lxc.DeviceArgs(spec)...)

	// Pass backend settings through as instance config, overriding the above
	args = append(args, lxc.SettingsArgs(b.cfg.Settings)...)
	return append(args, lxc.MarkArgs(spec)...)
}

func (b *Backend) Get(ctx context.Context, id string) (*types.Instance, error) {
	cmd := b.lxcCmd(ctx, "list", b.instanceName(id), "--format", "json")
	output, err := cli.Output(ctx, cmd, cli.InstanceAnswer)
	if err != nil {
		return nil, fmt.Errorf("failed to get instance: %w", err)
	}

	instance, err := lxc.ParseList(output, id)
	if err != nil {
		return nil, err
	}
	instance.BackendRef = b.instanceName(id)
	return instance, nil
}

// List returns containers and VMs, whatever the type of the backend is.
func (b *Backend) List(ctx context.Context) ([]types.ListedInstance, error) {
	return lxc.List(ctx, b.lxcCmd, b.remote)
}

func (b *Backend) Delete(ctx context.Context, id string, force bool) error {
	b.log.Info().Str("name", id).Bool("force", force).Msg("Deleting LXD instance")

	args := []string{"delete", b.instanceName(id)}
	if force {
		args = append(args, "--force")
	}

	cmd := b.lxcCmd(ctx, args...)
	output, err := cli.CombinedOutput(ctx, cmd)
	if err != nil {
		return fmt.Errorf("failed to delete instance: %w, output: %s", err, cli.Printable(output))
	}
	return nil
}

func (b *Backend) Start(ctx context.Context, id string) error {
	cmd := b.lxcCmd(ctx, "start", b.instanceName(id))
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

	cmd := b.lxcCmd(ctx, args...)
	output, err := cli.CombinedOutput(ctx, cmd)
	if err != nil {
		return fmt.Errorf("failed to stop instance: %w, output: %s", err, cli.Printable(output))
	}
	return nil
}

func (b *Backend) Exec(ctx context.Context, id string, cmdArgs []string, stdin io.Reader) (*types.ExecResult, error) {
	args := append([]string{"exec", b.instanceName(id), "--"}, cmdArgs...)
	cmd := b.lxcCmd(ctx, args...)
	return cli.Run(ctx, cmd, stdin)
}

// Command returns the lxc command that runs another one for a person.
func (b *Backend) Command(id string, cmdArgs []string, terminal bool) ([]string, error) {
	args := []string{"exec", b.instanceName(id)}
	if terminal {
		args = append(args, "-t")
	}
	args = append(append(args, "--"), cmdArgs...)
	return append([]string{"lxc"}, b.lxcArgs(args...)...), nil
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
	cmd := b.lxcCmd(ctx, "console", b.instanceName(id), "--show-log")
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

	args := []string{"exec", b.instanceName(id), "--", "sh", "-c", fmt.Sprintf("cat > %s && chmod %o %s", dst, mode, dst)}
	cmd := b.lxcCmd(ctx, args...)
	cmd.Stdin = bytes.NewReader(content)

	output, err := cli.CombinedOutput(ctx, cmd)
	if err != nil {
		return fmt.Errorf("failed to copy file: %w, output: %s", err, string(output))
	}
	return nil
}
