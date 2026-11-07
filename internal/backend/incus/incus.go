// Package incus implements the Incus VM and Container backends.
package incus

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"sort"
	"strings"
	"time"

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

func (b *Backend) incusCmd(ctx context.Context, args ...string) *exec.Cmd {
	if b.project != "" {
		args = append([]string{"--project", b.project}, args...)
	}
	return exec.CommandContext(ctx, "incus", args...)
}

// instanceName qualifies an instance name with the configured remote.
func (b *Backend) instanceName(name string) string {
	if b.remote != "" {
		return b.remote + ":" + name
	}
	return name
}

func (b *Backend) Initialize(ctx context.Context) error {
	args := []string{"version"}
	if b.remote != "" {
		args = append(args, b.remote+":")
	}
	cmd := b.incusCmd(ctx, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("incus CLI not available: %w", err)
	}
	b.log.Info().Str("version", strings.TrimSpace(string(output))).Msg("Incus initialized")
	return nil
}

func (b *Backend) Create(ctx context.Context, spec types.InstanceSpec) (*types.Instance, error) {
	b.log.Info().Str("name", spec.Name).Str("image", spec.Image).Msg("Creating Incus instance")

	cmd := b.incusCmd(ctx, b.launchArgs(spec)...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("failed to create instance: %w, output: %s", err, string(output))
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

	// Add resource limits
	if spec.CPUs > 0 {
		args = append(args, "-c", fmt.Sprintf("limits.cpu=%d", spec.CPUs))
	}
	if spec.MemoryMB > 0 {
		args = append(args, "-c", fmt.Sprintf("limits.memory=%dMiB", spec.MemoryMB))
	}

	// Allow nested containers, VMs nest natively and reject these keys
	if spec.Nested && b.backendType == types.BackendIncusContainer {
		args = append(args,
			"-c", "security.nesting=true",
			"-c", "security.syscalls.intercept.mknod=true",
			"-c", "security.syscalls.intercept.setxattr=true",
		)
	}

	// Pass backend settings through as instance config, sorted for stable args
	keys := make([]string, 0, len(b.cfg.Settings))
	for k := range b.cfg.Settings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "-c", fmt.Sprintf("%s=%s", k, b.cfg.Settings[k]))
	}

	return args
}

type incusInstance struct {
	Name      string `json:"name"`
	Status    string `json:"status"`
	Type      string `json:"type"`
	Addresses []struct {
		Family  string `json:"family"`
		Address string `json:"address"`
	} `json:"addresses"`
}

func (b *Backend) Get(ctx context.Context, id string) (*types.Instance, error) {
	cmd := b.incusCmd(ctx, "list", b.instanceName(id), "--format", "json")
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("failed to get instance: %w", err)
	}

	var instances []incusInstance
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
	for _, addr := range inst.Addresses {
		if addr.Family == "inet" && !strings.HasPrefix(addr.Address, "127.") {
			ip = addr.Address
			break
		}
	}

	return &types.Instance{
		ID:         inst.Name,
		Name:       inst.Name,
		Status:     status,
		IPAddress:  ip,
		BackendRef: inst.Name,
	}, nil
}

func (b *Backend) Delete(ctx context.Context, id string, force bool) error {
	b.log.Info().Str("name", id).Bool("force", force).Msg("Deleting Incus instance")

	args := []string{"delete", b.instanceName(id)}
	if force {
		args = append(args, "--force")
	}

	cmd := b.incusCmd(ctx, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed to delete instance: %w, output: %s", err, string(output))
	}
	return nil
}

func (b *Backend) Start(ctx context.Context, id string) error {
	cmd := b.incusCmd(ctx, "start", b.instanceName(id))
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

	cmd := b.incusCmd(ctx, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed to stop instance: %w, output: %s", err, string(output))
	}
	return nil
}

func (b *Backend) Exec(ctx context.Context, id string, cmdArgs []string, stdin io.Reader) (*types.ExecResult, error) {
	args := append([]string{"exec", b.instanceName(id), "--"}, cmdArgs...)
	cmd := b.incusCmd(ctx, args...)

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
			// For VMs, wait for the agent to be ready
			if b.backendType == types.BackendIncusVM {
				result, err := b.Exec(ctx, id, []string{"echo", "ready"}, nil)
				if err == nil && result.ExitCode == 0 {
					return nil
				}
			} else {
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

	// Write content via exec
	args := []string{"exec", b.instanceName(id), "--", "sh", "-c", fmt.Sprintf("cat > %s && chmod %o %s", dst, mode, dst)}
	cmd := b.incusCmd(ctx, args...)
	cmd.Stdin = bytes.NewReader(content)

	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed to copy file: %w, output: %s", err, string(output))
	}
	return nil
}
