// Package orbstack implements the Orbstack backend.
package orbstack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/cli"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/cloudinit"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// DefaultArch is the architecture of a machine if the pool sets none.
const DefaultArch = "amd64"

var (
	isolatedSetting = types.BackendSetting{
		Name:        "isolated",
		Description: "Runners cannot access files on the Mac or run commands on it.",
		Default:     "true",
		Bool:        true,
	}
	isolateNetworkSetting = types.BackendSetting{
		Name:        "isolate_network",
		Description: "Runners also cannot connect to servers on the Mac or to other Orbstack machines. Needs isolated, and defaults to the same value.",
		Bool:        true,
	}
)

// Settings are the backend settings that the configuration can contain.
var Settings = []types.BackendSetting{isolatedSetting, isolateNetworkSetting}

// Backend implements the Orbstack backend using the orb CLI.
type Backend struct {
	name           string
	isolated       bool
	isolateNetwork bool
	cfg            config.BackendConfig
	log            *logging.Logger
}

// New creates a new Orbstack backend. Its machines are isolated unless the
// settings say otherwise.
func New(cfg config.BackendConfig, log *logging.Logger) (*Backend, error) {
	isolated, isolateNetwork, err := isolation(cfg.Settings)
	if err != nil {
		return nil, err
	}

	return &Backend{
		name:           cfg.Name,
		isolated:       isolated,
		isolateNetwork: isolateNetwork,
		cfg:            cfg,
		log:            log,
	}, nil
}

// isolation returns whether machines are kept away from the Mac's files, and from
// its servers.
func isolation(settings map[string]string) (isolated, network bool, err error) {
	if isolated, err = boolSetting(settings, isolatedSetting, true); err != nil {
		return false, false, err
	}
	if network, err = boolSetting(settings, isolateNetworkSetting, isolated); err != nil {
		return false, false, err
	}
	if network && !isolated {
		return false, false, fmt.Errorf("setting isolate_network needs isolated to be true")
	}
	return isolated, network, nil
}

// IsolatesNetwork reports whether the settings of a backend keep its machines from
// connecting to servers on the Mac. Invalid settings do not.
func IsolatesNetwork(settings map[string]string) bool {
	_, network, err := isolation(settings)
	return err == nil && network
}

// boolSetting parses a backend setting, which is def when it is not set and
// has no default of its own.
func boolSetting(settings map[string]string, setting types.BackendSetting, def bool) (bool, error) {
	v := setting.Get(settings)
	if v == "" {
		return def, nil
	}
	enabled, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("setting %s must be true or false, got %q", setting.Name, v)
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
	return []types.InstanceSetting{types.SettingArch, types.SettingCPUs, types.SettingMemoryMB, types.SettingDiskGB, types.SettingUserData}
}

// OnThisHost is always true, since the backend has no remote.
func (b *Backend) OnThisHost(context.Context) bool { return true }

func (b *Backend) Initialize(ctx context.Context) error {
	// Check if orb CLI is available
	cmd := orbCommand(ctx, "version")
	output, err := cli.CombinedOutput(ctx, cmd)
	if err != nil {
		return fmt.Errorf("orb CLI not available: %w", err)
	}
	b.log.Info().Str("version", strings.TrimSpace(string(output))).Msg("Orbstack initialized")
	return nil
}

func (b *Backend) Create(ctx context.Context, spec types.InstanceSpec) (*types.Instance, error) {
	b.log.Info().Str("name", spec.Name).Str("image", spec.Image).Msg("Creating Orbstack machine")

	// Create the machine using orb create
	if _, err := orb(ctx, b.createArgs(spec)...); err != nil {
		if strings.Contains(err.Error(), "unknown flag") {
			return nil, fmt.Errorf("failed to create machine, cpus, memory_mb and disk_gb need Orbstack 2.2.0 or later, and isolation needs 2.1.2 or later unless the backend sets isolated to false: %w", err)
		}
		return nil, fmt.Errorf("failed to create machine: %w", err)
	}

	if spec.UserData != "" {
		if err := cloudinit.Wait(ctx, b.Exec, spec.Name); err != nil {
			return nil, err
		}
	}

	// Get machine info
	instance, err := b.Get(ctx, spec.Name)
	if err != nil {
		return nil, fmt.Errorf("failed to get machine info: %w", err)
	}

	return instance, nil
}

// machineArch returns the architecture of a machine, which is DefaultArch by default.
func machineArch(spec types.InstanceSpec) string {
	if spec.Arch == "" {
		return DefaultArch
	}
	return spec.Arch
}

// createArgs builds the orb create arguments.
func (b *Backend) createArgs(spec types.InstanceSpec) []string {
	args := []string{"create", "-a", machineArch(spec)}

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
	if spec.UserData != "" {
		args = append(args, "--user-data", spec.UserData)
	}

	return append(args, spec.Image, spec.Name)
}

// runArgs builds the arguments that run a command as root in a machine.
func runArgs(id string, cmd ...string) []string {
	return append([]string{"run", "-m", id, "-u", "root"}, cmd...)
}

// orbVariables are all that orb gets from the environment. It passes some variables on to
// the machine, such as the address of a proxy, which can have a password, and all that
// ORBENV and WSLENV name.
var orbVariables = regexp.MustCompile(`^(?:PATH|HOME|USER|LOGNAME|TMPDIR|TERM|COLORTERM|LANG|LC_[A-Z]+)=`)

// Environment returns the variables of an environment that orb may get.
func Environment(environment []string) []string {
	kept := []string{} // With nil, a command would get all
	for _, variable := range environment {
		if orbVariables.MatchString(variable) {
			kept = append(kept, variable)
		}
	}
	return kept
}

// orbCommand returns an orb command that keeps the variables of arvm out of the machine.
func orbCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "orb", args...)
	cmd.Env = Environment(os.Environ())
	return cmd
}

// orb runs an orb command and returns its standard output. If the command fails,
// the error has the end of its output. The command ends with ctx, even if it left a
// child behind that keeps its output open.
func orb(ctx context.Context, args ...string) (string, error) {
	result, err := cli.Run(ctx, orbCommand(ctx, args...), nil)
	if err != nil {
		return "", err
	}
	if result.ExitCode != 0 {
		output := result.Stdout + result.Stderr
		// Create looks for this. It comes before a long description of all flags
		if i := strings.Index(output, "unknown flag"); i >= 0 && args[0] == "create" {
			output, _, _ = strings.Cut(output[i:], "\n")
		}
		return "", fmt.Errorf("exit status %d, output: %s", result.ExitCode, cli.Printable([]byte(output)))
	}
	return result.Stdout, nil
}

type orbMachine struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Distro  string `json:"distro"`
	Arch    string `json:"arch"`
	Default bool   `json:"default"`
}

func listMachines(ctx context.Context) ([]orbMachine, error) {
	output, err := orb(ctx, "list", "-f", "json")
	if err != nil {
		return nil, fmt.Errorf("failed to list machines: %w", err)
	}

	var machines []orbMachine
	if err := json.Unmarshal([]byte(output), &machines); err != nil {
		return nil, fmt.Errorf("failed to parse machine list: %w", err)
	}
	return machines, nil
}

func (b *Backend) Get(ctx context.Context, id string) (*types.Instance, error) {
	machines, err := listMachines(ctx)
	if err != nil {
		return nil, err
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

	return nil, fmt.Errorf("%w: %s", types.ErrInstanceNotFound, id)
}

// MeasuresDisk returns true. In a machine, df shows the disk that all of them share.
func (b *Backend) MeasuresDisk() bool { return true }

// diskScript prints the size of a machine's files. This also counts what is not on the disk
// yet, so that nothing has to be written first. That would hold up all machines, since they
// share a file system.
const diskScript = `set --
if command -v nice >/dev/null 2>&1; then set -- nice -n 19; fi
if command -v ionice >/dev/null 2>&1; then set -- "$@" ionice -c 3; fi
exec "$@" du -sxk /`

var diskSize = regexp.MustCompile(`^([0-9]{1,12})\s+/\s*$`)

// DiskUse returns the size of all files in a machine, with those that a clone shares with
// its base. Jobs can put anything in its output, so an error has none of it.
func (b *Backend) DiskUse(ctx context.Context, id string) (int64, error) {
	result, err := b.Exec(ctx, id, []string{"sh", "-c", diskScript}, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to add up the files: %w", err)
	}
	// du also fails if a file was deleted meanwhile, but still prints the size
	match := diskSize.FindStringSubmatch(result.Stdout)
	if match == nil {
		return 0, fmt.Errorf("failed to add up the files: exit code %d without a size", result.ExitCode)
	}
	size, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		return 0, errors.New("failed to add up the files: unexpected size")
	}
	return size << 10, nil
}

// List returns all machines on this Mac. Orbstack has no place for a mark, and does not say
// when a machine was created.
func (b *Backend) List(ctx context.Context) ([]types.ListedInstance, error) {
	machines, err := listMachines(ctx)
	if err != nil {
		return nil, err
	}
	instances := make([]types.ListedInstance, 0, len(machines))
	for _, m := range machines {
		instances = append(instances, types.ListedInstance{ID: m.Name, Name: m.Name})
	}
	return instances, nil
}

func (b *Backend) Delete(ctx context.Context, id string, force bool) error {
	b.log.Info().Str("name", id).Bool("force", force).Msg("Deleting Orbstack machine")

	args := []string{"delete", id}
	if force {
		args = append(args, "-f")
	}

	if _, err := orb(ctx, args...); err != nil {
		return fmt.Errorf("failed to delete machine: %w", err)
	}
	return nil
}

func (b *Backend) Start(ctx context.Context, id string) error {
	if _, err := orb(ctx, "start", id); err != nil {
		return fmt.Errorf("failed to start machine: %w", err)
	}
	return nil
}

func (b *Backend) Stop(ctx context.Context, id string, force bool) error {
	if _, err := orb(ctx, "stop", id); err != nil {
		return fmt.Errorf("failed to stop machine: %w", err)
	}
	return nil
}

func (b *Backend) Exec(ctx context.Context, id string, cmdArgs []string, stdin io.Reader) (*types.ExecResult, error) {
	cmd := orbCommand(ctx, runArgs(id, cmdArgs...)...)
	return cli.Run(ctx, cmd, stdin)
}

// Command returns the orb command that runs another one for a person.
// orb finds out by itself whether it has a terminal. Without a directory, it would use
// the current one, which a machine that is not isolated shares with the Mac. If /root is
// missing, orb uses /.
func (b *Backend) Command(id string, cmdArgs []string, terminal bool) ([]string, error) {
	return append(append([]string{"orb"}, runArgs(id, "-w", "/root", "--")...), cmdArgs...), nil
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
				return nil
			}
		}

		time.Sleep(time.Second)
	}

	return fmt.Errorf("timeout waiting for machine to be ready")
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
	cmd := orbCommand(ctx, runArgs(id, "sh", "-c", script)...)
	cmd.Stdin = bytes.NewReader(content)

	output, err := cli.CombinedOutput(ctx, cmd)
	if err != nil {
		return fmt.Errorf("failed to copy file: %w, output: %s", err, string(output))
	}
	return nil
}

// BaseKey covers the user data's contents, so that changing the file leads to a
// new base.
func (b *Backend) BaseKey(spec types.InstanceSpec) (string, error) {
	var userData []byte
	if spec.UserData != "" {
		var err error
		if userData, err = os.ReadFile(spec.UserData); err != nil {
			return "", fmt.Errorf("failed to read user_data: %w", err)
		}
	}
	key, err := json.Marshal(struct {
		Image          string
		Arch           string
		Isolated       bool
		IsolateNetwork bool
		HasUserData    bool
		UserData       []byte
	}{spec.Image, machineArch(spec), b.isolated, b.isolateNetwork, spec.UserData != "", userData})
	return string(key), err
}

// ListBases returns the names of all bases on this Mac, which Orbstack backends
// share.
func (b *Backend) ListBases(ctx context.Context) ([]string, error) {
	machines, err := listMachines(ctx)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, m := range machines {
		if strings.HasPrefix(m.Name, types.BasePrefix) || strings.HasPrefix(m.Name, types.BuildPrefix) {
			names = append(names, m.Name)
		}
	}
	return names, nil
}

// SealBase empties the machine ID, so that each clone generates its own when it
// boots.
func (b *Backend) SealBase(ctx context.Context, name, newName string) error {
	b.log.Info().Str("name", name).Str("base", newName).Msg("Sealing Orbstack base")

	if _, err := orb(ctx, runArgs(name, "truncate", "-s", "0", "/etc/machine-id")...); err != nil {
		return fmt.Errorf("failed to empty the machine ID: %w", err)
	}
	if err := b.Stop(ctx, name, false); err != nil {
		return err
	}
	if _, err := orb(ctx, "rename", name, newName); err != nil {
		return fmt.Errorf("failed to rename machine: %w", err)
	}
	return nil
}

// Clone sets the limits before it starts the machine, so that no job runs
// without them.
func (b *Backend) Clone(ctx context.Context, base string, spec types.InstanceSpec) (*types.Instance, error) {
	b.log.Info().Str("name", spec.Name).Str("base", base).Msg("Cloning Orbstack machine")

	if _, err := orb(ctx, "clone", base, spec.Name); err != nil {
		return nil, fmt.Errorf("failed to clone machine: %w", err)
	}
	for _, limit := range []struct {
		option string
		value  int64
	}{
		{"cpu", int64(spec.CPUs)},
		{"memory_mib", int64(spec.MemoryMB)},
		{"disk_bytes", int64(spec.DiskGB) << 30},
	} {
		if limit.value <= 0 {
			continue
		}
		option := "machine." + spec.Name + "." + limit.option
		if _, err := orb(ctx, "config", "set", option, strconv.FormatInt(limit.value, 10)); err != nil {
			return nil, fmt.Errorf("failed to set %s of the machine, cpus, memory_mb and disk_gb need Orbstack 2.2.0 or later: %w", limit.option, err)
		}
	}
	if err := b.Start(ctx, spec.Name); err != nil {
		return nil, err
	}
	return &types.Instance{
		ID:         spec.Name,
		Name:       spec.Name,
		Status:     types.StatusRunning,
		BackendRef: spec.Name,
	}, nil
}
