// Package lxc holds what the Incus and LXD backends share, since both CLIs
// print instances in the same format.
package lxc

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
	"unicode"
	"unicode/utf8"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/cli"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/cloudinit"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/naming"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

type instance struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	// State is null when the instance's state could not be read
	State *struct {
		Network map[string]struct {
			Addresses []struct {
				Family  string `json:"family"`
				Address string `json:"address"`
				Scope   string `json:"scope"`
			} `json:"addresses"`
		} `json:"network"`
	} `json:"state"`
}

// ParseList returns the named instance from the output of `list --format json`.
// The CLIs treat the name as a filter that also matches longer names, so the
// output can contain other instances. The error wraps types.ErrInstanceNotFound
// if the instance is not in the list.
func ParseList(output []byte, name string) (*types.Instance, error) {
	var instances []instance
	if err := json.Unmarshal(output, &instances); err != nil {
		return nil, fmt.Errorf("failed to parse instance list: %w", err)
	}

	for _, inst := range instances {
		if inst.Name == name {
			return &types.Instance{
				ID:         inst.Name,
				Name:       inst.Name,
				Status:     inst.status(),
				IPAddress:  inst.ipAddress(),
				BackendRef: inst.Name,
			}, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", types.ErrInstanceNotFound, name)
}

// List returns all instances of a remote. command and remote are those of CheckAccess.
func List(ctx context.Context, command func(ctx context.Context, args ...string) *exec.Cmd, remote string) ([]types.ListedInstance, error) {
	args := []string{"list"}
	if remote != "" {
		args = append(args, remote+":")
	}
	// The default columns need the state of each instance, whose size a job can choose, for
	// example with many addresses. JSON has the fields of an instance with any column
	output, err := cli.Output(ctx, command(ctx, append(args, "-c", "n", "--format", "json")...), cli.ListAnswer)
	if err != nil {
		return nil, fmt.Errorf("failed to list instances: %w", withStderr(err))
	}
	return parseInstances(output)
}

// parseInstances returns all instances from the output of `list --format json`. If a
// member of a cluster is offline, its instances are listed without their config. They are
// left out and named in the error, since they would look like instances without a mark.
func parseInstances(output []byte) ([]types.ListedInstance, error) {
	var instances []struct {
		Name      string            `json:"name"`
		Status    string            `json:"status"`
		Config    map[string]string `json:"config"`
		CreatedAt time.Time         `json:"created_at"`
	}
	if err := json.Unmarshal(output, &instances); err != nil {
		return nil, fmt.Errorf("failed to parse instance list: %w", err)
	}
	var listed []types.ListedInstance
	var unreadable []string
	for _, i := range instances {
		if len(i.Config) == 0 && strings.EqualFold(i.Status, "error") {
			unreadable = append(unreadable, i.Name)
			continue
		}
		listed = append(listed, types.ListedInstance{ID: i.Name, Name: i.Name, Mark: i.Config[markKey], CreatedAt: i.CreatedAt})
	}
	if len(unreadable) > 0 {
		return listed, fmt.Errorf("the server could not read these instances: %s", strings.Join(unreadable, ", "))
	}
	return listed, nil
}

func (i instance) status() types.InstanceStatus {
	switch strings.ToLower(i.Status) {
	case "running":
		return types.StatusRunning
	case "starting":
		return types.StatusStarting
	case "stopping":
		return types.StatusStopping
	}
	return types.StatusStopped
}

// ipAddress returns the first global IPv4 address by interface name.
func (i instance) ipAddress() string {
	if i.State == nil {
		return ""
	}

	names := make([]string, 0, len(i.State.Network))
	for name := range i.State.Network {
		// Docker's bridges inside the instance are not reachable from outside
		if name != "docker0" && !strings.HasPrefix(name, "br-") {
			names = append(names, name)
		}
	}
	sort.Strings(names)

	for _, name := range names {
		for _, addr := range i.State.Network[name].Addresses {
			if addr.Family == "inet" && addr.Scope == "global" {
				return addr.Address
			}
		}
	}
	return ""
}

// readyScript succeeds once the guest has booted. Commands already run while
// the guest is booting, but it may not have network yet and can miss a request
// to shut down. A degraded guest has booted with some failed units.
const readyScript = `case "$(readlink -f /sbin/init)" in */systemd) ;; *) exit 0 ;; esac
case "$(systemctl is-system-running 2>/dev/null)" in running|degraded) exit 0 ;; esac
exit 1`

// ReadyCommand returns a command that succeeds once the guest has booted.
// Guests without systemd are ready as soon as they can run it.
func ReadyCommand() []string {
	return []string{"sh", "-c", readyScript}
}

// DeviceArgs returns the launch arguments that set the size of the root disk and the
// speed of the disk and the network. Both CLIs copy a device from the instance's profiles
// and change these options, so the storage pool and others set there are kept. The
// devices must be named root and eth0, as in the default profile. The network of
// ResourceArgs is also named eth0.
func DeviceArgs(spec types.InstanceSpec) []string {
	var args []string
	if spec.DiskGB > 0 {
		args = append(args, "-d", fmt.Sprintf("root,size=%dGiB", spec.DiskGB))
	}
	if spec.DiskMBPerSecond > 0 {
		args = append(args, "-d", fmt.Sprintf("root,limits.max=%dMB", spec.DiskMBPerSecond))
	}
	if spec.NetworkMbitPerSecond > 0 {
		args = append(args, "-d", fmt.Sprintf("eth0,limits.max=%dMbit", spec.NetworkMbitPerSecond))
	}
	return args
}

// ResourceArgs returns the launch arguments for the profiles and the network of an
// instance. Without profiles, both CLIs use the one named default. The network replaces
// the device eth0 of the profiles.
func ResourceArgs(spec types.InstanceSpec) []string {
	var args []string
	for _, name := range spec.Profiles {
		args = append(args, "--profile", name)
	}
	if spec.Network != "" {
		args = append(args, "--network", spec.Network)
	}
	return args
}

// answerRoom is what the answer about an instance can have besides its user data.
const answerRoom = 1 << 20

// LaunchConfig returns the instance config that launch reads from stdin, or nil
// if there is none. It has the user data, which can be too large for an
// argument and which other users of the host could read there. Both CLIs let
// config given as arguments override it.
func LaunchConfig(spec types.InstanceSpec) (io.Reader, error) {
	if spec.UserData == "" {
		return nil, nil
	}
	data, err := os.ReadFile(spec.UserData)
	if err != nil {
		return nil, fmt.Errorf("failed to read user_data: %w", err)
	}
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("user_data must be a text file: %s", spec.UserData)
	}

	// The CLIs expect YAML, which JSON is a subset of
	launchConfig, err := json.Marshal(map[string]any{
		"config": map[string]string{"cloud-init.user-data": string(data)},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to encode user_data: %w", err)
	}
	// Both servers answer with the config of the instance twice, encoded like this
	if 2*len(launchConfig)+answerRoom > int(cli.InstanceAnswer) {
		return nil, fmt.Errorf("user_data is too large for Incus and LXD: %s", spec.UserData)
	}
	return bytes.NewReader(launchConfig), nil
}

// WaitForUserData waits for cloud-init to apply the user data of a new
// instance, if it has any.
func WaitForUserData(ctx context.Context, exec cloudinit.Exec, spec types.InstanceSpec) error {
	if spec.UserData == "" {
		return nil
	}
	err := cloudinit.WaitFromBoot(ctx, exec, spec.Name)
	if errors.Is(err, cloudinit.ErrNotInstalled) {
		return fmt.Errorf("%w: %s, on the images: server only variants that end in /cloud do", err, spec.Image)
	}
	return err
}

// LaunchError describes a failed launch, and points at disk_gb and the limits of the
// speed when these are what made it fail.
func LaunchError(err error, output []byte, spec types.InstanceSpec) error {
	hint := ""
	text := strings.ToLower(string(output))
	if spec.DiskGB > 0 {
		for _, s := range []string{"exceeds specified volume size", "cannot be shrunk", "quota exceeded"} {
			if strings.Contains(text, s) {
				hint = fmt.Sprintf(", disk_gb: %d is too small for image %s", spec.DiskGB, spec.Image)
			}
		}
	}
	if strings.Contains(text, `cannot override config for device "root"`) {
		switch {
		case spec.DiskGB > 0 && spec.DiskMBPerSecond > 0:
			hint = ", disk_gb and disk_mb_per_second need a root disk named root in the instance's profiles"
		case spec.DiskGB > 0:
			hint = ", disk_gb needs a root disk named root in the instance's profiles"
		case spec.DiskMBPerSecond > 0:
			hint = ", disk_mb_per_second needs a root disk named root in the instance's profiles"
		}
	}
	if spec.NetworkMbitPerSecond > 0 {
		if strings.Contains(text, `cannot override config for device "eth0"`) {
			hint = ", network_mbit_per_second needs a network device named eth0 in the instance's profiles, or a network"
		}
		if strings.Contains(text, `"eth0": invalid device option "limits.max"`) {
			hint = ", network_mbit_per_second needs a network device of the type bridged, p2p or routed, or ovn with Incus"
		}
	}
	return fmt.Errorf("failed to create instance%s: %w, output: %s", hint, err, string(output))
}

// SettingsArgs returns the launch arguments that pass a backend's settings
// through as instance config, sorted by key for stable arguments. They go last,
// since both CLIs keep the last value given for a key, so a setting overrides
// the config that arvm sets itself, except for MarkArgs.
func SettingsArgs(settings map[string]string) []string {
	keys := make([]string, 0, len(settings))
	for k := range settings {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	args := make([]string, 0, 2*len(keys))
	for _, k := range keys {
		args = append(args, "-c", fmt.Sprintf("%s=%s", k, settings[k]))
	}
	return args
}

// markKey is the config key with the mark of the server that created an instance.
const markKey = "user.arvm.server"

// MarkArgs returns the launch arguments that mark an instance with its server. They go
// after those of SettingsArgs, so that no setting can replace the mark.
func MarkArgs(spec types.InstanceSpec) []string {
	mark := naming.Mark(spec.Server, spec.Name)
	if mark == "" {
		return nil
	}
	return []string{"-c", markKey + "=" + mark}
}

// IsLocal reports whether a remote is the server of this host, which both CLIs call
// local. Without a remote, it asks the CLI for its default one.
func IsLocal(ctx context.Context, command func(ctx context.Context, args ...string) *exec.Cmd, remote string) bool {
	if remote == "" {
		output, err := cli.Output(ctx, command(ctx, "remote", "get-default"), cli.ShortAnswer)
		if err != nil {
			return false
		}
		remote = strings.TrimSpace(string(output))
	}
	return remote == "local"
}

// CheckAccess returns an error unless the server of a remote answers, trusts the client
// and has the project. Both can be empty. command returns a command of the backend's
// tool for the project. The version that the tools print is no such check, since they
// also print one for a server that does not answer.
func CheckAccess(ctx context.Context, command func(ctx context.Context, args ...string) *exec.Cmd, remote, project string) error {
	server := ""
	list := []string{"list"}
	if remote != "" {
		server = remote + ":"
		list = append(list, server)
	}
	if err := check(ctx, command(ctx, append(list, "--format", "csv", "-c", "n")...)); err != nil {
		return fmt.Errorf("failed to list instances: %w", err)
	}
	if project == "" {
		return nil
	}
	// The list is just empty if there is no such project
	if err := check(ctx, command(ctx, "project", "show", server+project)); err != nil {
		return fmt.Errorf("failed to look up project %s: %w", project, err)
	}
	return nil
}

// Find returns an error if instances cannot use a network or a profile, depending on the
// setting. command and remote are those of CheckAccess.
func Find(ctx context.Context, command func(ctx context.Context, args ...string) *exec.Cmd, remote string, setting types.InstanceSetting, name string) error {
	kind := "network"
	if setting == types.SettingProfiles {
		kind = "profile"
	}
	if remote != "" {
		name = remote + ":" + name
	}
	return check(ctx, command(ctx, kind, "show", name))
}

// check runs a command without its output, which can have a line for each instance.
func check(ctx context.Context, cmd *exec.Cmd) error {
	return withStderr(cli.Discard(ctx, cmd, cli.ListAnswer))
}

// withStderr adds the end of what a command printed to stderr to its error, without
// characters that could control a terminal, since it can come from the server.
func withStderr(err error) error {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return fmt.Errorf("%w: %s", err, printable(exitErr.Stderr))
	}
	return err
}

// printable returns the end of an output for an error.
func printable(output []byte) string {
	const limit = 2 << 10
	output = output[max(0, len(output)-limit):]
	text := strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)) {
			return '?'
		}
		return r
	}, strings.ToValidUTF8(string(output), "?"))
	return strings.TrimSpace(text)
}
