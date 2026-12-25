// Package orbstack implements the Orbstack backend.
package orbstack

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/cli"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// Backend implements the Orbstack backend using the orb CLI.
type Backend struct {
	name           string
	isolated       bool
	isolateNetwork bool
	userData       string // Path of a cloud-init user data file
	cfg            config.BackendConfig
	log            *logging.Logger
}

// New creates a new Orbstack backend. Its machines are isolated unless the
// settings say otherwise.
func New(cfg config.BackendConfig, log *logging.Logger) (*Backend, error) {
	isolated, err := boolSetting(cfg.Settings, "isolated", true)
	if err != nil {
		return nil, err
	}
	isolateNetwork, err := boolSetting(cfg.Settings, "isolate_network", isolated)
	if err != nil {
		return nil, err
	}
	if isolateNetwork && !isolated {
		return nil, fmt.Errorf("setting isolate_network needs isolated to be true")
	}

	return &Backend{
		name:           cfg.Name,
		isolated:       isolated,
		isolateNetwork: isolateNetwork,
		userData:       cfg.Settings["user_data"],
		cfg:            cfg,
		log:            log,
	}, nil
}

// boolSetting parses a backend setting, which is def when it is not set.
func boolSetting(settings map[string]string, key string, def bool) (bool, error) {
	v := settings[key]
	if v == "" {
		return def, nil
	}
	enabled, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("setting %s must be true or false, got %q", key, v)
	}
	return enabled, nil
}

func (b *Backend) Type() types.BackendType {
	return types.BackendOrbstack
}

func (b *Backend) Name() string {
	return b.name
}

// InstanceSettings returns the instance settings that the backend applies.
func (b *Backend) InstanceSettings() []types.InstanceSetting {
	return []types.InstanceSetting{types.SettingArch, types.SettingCPUs, types.SettingMemoryMB, types.SettingDiskGB}
}

func (b *Backend) Initialize(ctx context.Context) error {
	if b.userData != "" {
		f, err := os.Open(b.userData)
		if err != nil {
			return fmt.Errorf("failed to read user_data: %w", err)
		}
		_ = f.Close()
	}

	// Check if orb CLI is available
	cmd := exec.CommandContext(ctx, "orb", "version")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("orb CLI not available: %w", err)
	}
	b.log.Info().Str("version", strings.TrimSpace(string(output))).Msg("Orbstack initialized")
	return nil
}

func (b *Backend) Create(ctx context.Context, spec types.InstanceSpec) (*types.Instance, error) {
	b.log.Info().Str("name", spec.Name).Str("image", spec.Image).Msg("Creating Orbstack machine")

	// Create the machine using orb create
	cmd := exec.CommandContext(ctx, "orb", b.createArgs(spec)...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		if strings.Contains(string(output), "unknown flag") {
			return nil, fmt.Errorf("failed to create machine, cpus, memory_mb and disk_gb need Orbstack 2.2.0 or later, and isolation needs 2.1.2 or later unless the backend sets isolated to false: %w, output: %s", err, string(output))
		}
		return nil, fmt.Errorf("failed to create machine: %w, output: %s", err, string(output))
	}

	// Get machine info
	instance, err := b.Get(ctx, spec.Name)
	if err != nil {
		return nil, fmt.Errorf("failed to get machine info: %w", err)
	}

	return instance, nil
}

// createArgs builds the orb create arguments, defaulting to amd64.
func (b *Backend) createArgs(spec types.InstanceSpec) []string {
	arch := spec.Arch
	if arch == "" {
		arch = "amd64"
	}
	args := []string{"create", "-a", arch}

	// Add resource limits, memory is in MiB and disk in GiB
	if spec.CPUs > 0 {
		args = append(args, "--cpus", strconv.Itoa(spec.CPUs))
	}
	if spec.MemoryMB > 0 {
		args = append(args, "--memory", strconv.Itoa(spec.MemoryMB))
	}
	if spec.DiskGB > 0 {
		args = append(args, "--disk", strconv.Itoa(spec.DiskGB))
	}

	// Keep the machine away from the Mac, and from other machines
	if b.isolated {
		args = append(args, "--isolated")
	}
	if b.isolateNetwork {
		args = append(args, "--isolate-network")
	}
	if b.userData != "" {
		args = append(args, "--user-data", b.userData)
	}

	return append(args, spec.Image, spec.Name)
}

// runArgs builds the arguments that run a command as root in a machine.
func runArgs(id string, cmd ...string) []string {
	return append([]string{"run", "-m", id, "-u", "root"}, cmd...)
}

type orbMachine struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Distro  string `json:"distro"`
	Arch    string `json:"arch"`
	Default bool   `json:"default"`
}

func (b *Backend) Get(ctx context.Context, id string) (*types.Instance, error) {
	cmd := exec.CommandContext(ctx, "orb", "list", "-f", "json")
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("failed to list machines: %w", err)
	}

	var machines []orbMachine
	if err := json.Unmarshal(output, &machines); err != nil {
		return nil, fmt.Errorf("failed to parse machine list: %w", err)
	}

	for _, m := range machines {
		if m.Name == id {
			status := types.StatusStopped
			if m.State == "running" {
				status = types.StatusRunning
			} else if m.State == "starting" {
				status = types.StatusStarting
			}

			return &types.Instance{
				ID:         m.Name,
				Name:       m.Name,
				Status:     status,
				BackendRef: m.Name,
			}, nil
		}
	}

	return nil, fmt.Errorf("machine not found: %s", id)
}

func (b *Backend) Delete(ctx context.Context, id string, force bool) error {
	b.log.Info().Str("name", id).Bool("force", force).Msg("Deleting Orbstack machine")

	args := []string{"delete", id}
	if force {
		args = append(args, "-f")
	}

	cmd := exec.CommandContext(ctx, "orb", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed to delete machine: %w, output: %s", err, string(output))
	}
	return nil
}

func (b *Backend) Start(ctx context.Context, id string) error {
	cmd := exec.CommandContext(ctx, "orb", "start", id)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed to start machine: %w, output: %s", err, string(output))
	}
	return nil
}

func (b *Backend) Stop(ctx context.Context, id string, force bool) error {
	args := []string{"stop", id}
	cmd := exec.CommandContext(ctx, "orb", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed to stop machine: %w, output: %s", err, string(output))
	}
	return nil
}

func (b *Backend) Exec(ctx context.Context, id string, cmdArgs []string, stdin io.Reader) (*types.ExecResult, error) {
	cmd := exec.CommandContext(ctx, "orb", runArgs(id, cmdArgs...)...)
	return cli.Run(ctx, cmd, stdin)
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
			// Try to run a simple command to verify it's really ready
			result, err := b.Exec(ctx, id, []string{"echo", "ready"}, nil)
			if err == nil && result.ExitCode == 0 {
				return b.checkCloudInit(ctx, id, time.Until(deadline))
			}
		}

		time.Sleep(time.Second)
	}

	return fmt.Errorf("timeout waiting for machine to be ready")
}

// checkCloudInit waits for cloud-init to apply the user data, if there is any,
// so that a runner missing its packages does not take jobs.
func (b *Backend) checkCloudInit(ctx context.Context, id string, timeout time.Duration) error {
	if b.userData == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	result, err := b.Exec(ctx, id, []string{"cloud-init", "status", "--wait", "--long"}, nil)
	if err != nil {
		return fmt.Errorf("failed to wait for cloud-init: %w", err)
	}
	return cloudInitError(result)
}

// cloudInitError returns an error unless cloud-init succeeded. Its exit code is
// 2 when it finished with recoverable errors, such as an unknown key.
func cloudInitError(result *types.ExecResult) error {
	if result.ExitCode == 0 || result.ExitCode == 2 {
		return nil
	}
	return fmt.Errorf("cloud-init failed with exit code %d: %s%s", result.ExitCode, result.Stdout, result.Stderr)
}

func (b *Backend) GetLogs(ctx context.Context, id string, since time.Time) (io.ReadCloser, error) {
	// Orbstack doesn't have a native log streaming, return empty reader
	return io.NopCloser(strings.NewReader("")), nil
}

func (b *Backend) CopyFile(ctx context.Context, id string, src io.Reader, dst string, mode int) error {
	// Read content
	content, err := io.ReadAll(src)
	if err != nil {
		return fmt.Errorf("failed to read source: %w", err)
	}

	// Use cat to write the file via stdin
	script := fmt.Sprintf("cat > %s && chmod %o %s", dst, mode, dst)
	cmd := exec.CommandContext(ctx, "orb", runArgs(id, "sh", "-c", script)...)
	cmd.Stdin = bytes.NewReader(content)

	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed to copy file: %w, output: %s", err, string(output))
	}
	return nil
}
