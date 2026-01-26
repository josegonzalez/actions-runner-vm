// Package lxd implements the LXD cluster backend.
package lxd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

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

func (b *Backend) lxcCmd(ctx context.Context, args ...string) *exec.Cmd {
	if b.project != "" {
		args = append([]string{"--project", b.project}, args...)
	}
	return exec.CommandContext(ctx, "lxc", args...)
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

func (b *Backend) Initialize(ctx context.Context) error {
	cmd := b.lxcCmd(ctx, "version")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("lxc CLI not available: %w", err)
	}
	b.log.Info().Str("version", strings.TrimSpace(string(output))).Msg("LXD initialized")
	return nil
}

func (b *Backend) Create(ctx context.Context, spec types.InstanceSpec) (*types.Instance, error) {
	b.log.Info().Str("name", spec.Name).Str("image", spec.Image).Msg("Creating LXD instance")

	args := []string{"launch", b.imageName(spec.Image), b.instanceName(spec.Name), "--vm"}

	if spec.CPUs > 0 {
		args = append(args, "-c", fmt.Sprintf("limits.cpu=%d", spec.CPUs))
	}
	if spec.MemoryMB > 0 {
		args = append(args, "-c", fmt.Sprintf("limits.memory=%dMiB", spec.MemoryMB))
	}

	cmd := b.lxcCmd(ctx, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("failed to create instance: %w, output: %s", err, string(output))
	}

	return b.Get(ctx, spec.Name)
}

type lxdInstance struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Type   string `json:"type"`
	State  struct {
		Network map[string]struct {
			Addresses []struct {
				Family  string `json:"family"`
				Address string `json:"address"`
				Scope   string `json:"scope"`
			} `json:"addresses"`
		} `json:"network"`
	} `json:"state"`
}

func (b *Backend) Get(ctx context.Context, id string) (*types.Instance, error) {
	cmd := b.lxcCmd(ctx, "list", b.instanceName(id), "--format", "json")
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("failed to get instance: %w", err)
	}

	var instances []lxdInstance
	if err := json.Unmarshal(output, &instances); err != nil {
		return nil, fmt.Errorf("failed to parse instance list: %w", err)
	}

	if len(instances) == 0 {
		return nil, fmt.Errorf("instance not found: %s", id)
	}

	inst := instances[0]
	status := types.StatusStopped
	switch strings.ToLower(inst.Status) {
	case "running":
		status = types.StatusRunning
	case "starting":
		status = types.StatusStarting
	case "stopping":
		status = types.StatusStopping
	}

	var ip string
	for _, iface := range inst.State.Network {
		for _, addr := range iface.Addresses {
			if addr.Family == "inet" && addr.Scope == "global" {
				ip = addr.Address
				break
			}
		}
		if ip != "" {
			break
		}
	}

	return &types.Instance{
		ID:         inst.Name,
		Name:       inst.Name,
		Status:     status,
		IPAddress:  ip,
		BackendRef: b.instanceName(id),
	}, nil
}

func (b *Backend) Delete(ctx context.Context, id string, force bool) error {
	b.log.Info().Str("name", id).Bool("force", force).Msg("Deleting LXD instance")

	args := []string{"delete", b.instanceName(id)}
	if force {
		args = append(args, "--force")
	}

	cmd := b.lxcCmd(ctx, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed to delete instance: %w, output: %s", err, string(output))
	}
	return nil
}

func (b *Backend) Start(ctx context.Context, id string) error {
	cmd := b.lxcCmd(ctx, "start", b.instanceName(id))
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed to start instance: %w, output: %s", err, string(output))
	}
	return nil
}

func (b *Backend) Stop(ctx context.Context, id string, force bool) error {
	args := []string{"stop", b.instanceName(id)}
	if force {
		args = append(args, "--force")
	}

	cmd := b.lxcCmd(ctx, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed to stop instance: %w, output: %s", err, string(output))
	}
	return nil
}

func (b *Backend) Exec(ctx context.Context, id string, cmdArgs []string, stdin io.Reader) (*types.ExecResult, error) {
	args := append([]string{"exec", b.instanceName(id), "--"}, cmdArgs...)
	cmd := b.lxcCmd(ctx, args...)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if stdin != nil {
		cmd.Stdin = stdin
	}

	err := cmd.Run()
	exitCode := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			return nil, err
		}
	}

	return &types.ExecResult{
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		ExitCode: exitCode,
	}, nil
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
			result, err := b.Exec(ctx, id, []string{"echo", "ready"}, nil)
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
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("failed to get console log: %w", err)
	}
	return io.NopCloser(bytes.NewReader(output)), nil
}

func (b *Backend) CopyFile(ctx context.Context, id string, src io.Reader, dst string, mode int) error {
	content, err := io.ReadAll(src)
	if err != nil {
		return fmt.Errorf("failed to read source: %w", err)
	}

	args := []string{"exec", b.instanceName(id), "--", "sh", "-c", fmt.Sprintf("cat > %s && chmod %o %s", dst, mode, dst)}
	cmd := b.lxcCmd(ctx, args...)
	cmd.Stdin = bytes.NewReader(content)

	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed to copy file: %w, output: %s", err, string(output))
	}
	return nil
}
