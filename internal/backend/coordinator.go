package backend

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/docker"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/firecracker"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/incus"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/lxd"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/orbstack"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// Coordinator manages multiple backends.
type Coordinator struct {
	backends    map[string]types.Backend
	maintainers []maintainer
	log         *logging.Logger
	mu          sync.RWMutex
}

// maintainer is a backend with work to do in the background.
type maintainer interface {
	// Maintain works until ctx ends.
	Maintain(ctx context.Context)
}

// NewCoordinator creates a new backend coordinator. The operations on its
// backends are counted in m.
func NewCoordinator(configs []config.BackendConfig, m *metrics.Metrics, log *logging.Logger) (*Coordinator, error) {
	c := &Coordinator{
		backends: make(map[string]types.Backend),
		log:      log,
	}

	firecrackers := 0
	for _, cfg := range configs {
		// Firecracker backends share host state such as TAP names and subnets
		if types.BackendType(cfg.Type) == types.BackendFirecracker {
			firecrackers++
			if firecrackers > 1 {
				return nil, fmt.Errorf("only one firecracker backend is supported, found another: %s", cfg.Name)
			}
		}

		backend, err := c.createBackend(cfg)
		if err != nil {
			return nil, fmt.Errorf("failed to create backend %s: %w", cfg.Name, err)
		}
		// Instrument hides methods that are not in types.Backend
		if mt, ok := backend.(maintainer); ok {
			c.maintainers = append(c.maintainers, mt)
		}
		c.backends[cfg.Name] = Instrument(backend, m)
	}

	return c, nil
}

func (c *Coordinator) createBackend(cfg config.BackendConfig) (types.Backend, error) {
	switch types.BackendType(cfg.Type) {
	case types.BackendOrbstack:
		return orbstack.New(cfg, c.log.WithComponent("orbstack"))
	case types.BackendIncusVM:
		return incus.NewVM(cfg, c.log.WithComponent("incus-vm"))
	case types.BackendIncusContainer:
		return incus.NewContainer(cfg, c.log.WithComponent("incus-container"))
	case types.BackendLXD:
		return lxd.New(cfg, c.log.WithComponent("lxd"))
	case types.BackendDocker:
		return docker.New(cfg, c.log.WithComponent("docker"))
	case types.BackendFirecracker:
		return firecracker.New(cfg, c.log.WithComponent("firecracker"))
	default:
		return nil, fmt.Errorf("unknown backend type: %s", cfg.Type)
	}
}

// Initialize initializes all backends.
func (c *Coordinator) Initialize(ctx context.Context) error {
	c.mu.RLock()
	defer c.mu.RUnlock()

	for name, backend := range c.backends {
		c.log.Info().Str("backend", name).Str("type", string(backend.Type())).Msg("Initializing backend")
		if err := backend.Initialize(ctx); err != nil {
			return fmt.Errorf("failed to initialize backend %s: %w", name, err)
		}
	}
	return nil
}

// Maintain does the background work of all backends that have any. It returns
// when all of them have ended, which they do when ctx ends.
func (c *Coordinator) Maintain(ctx context.Context) {
	var wg sync.WaitGroup
	for _, mt := range c.maintainers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mt.Maintain(ctx)
		}()
	}
	wg.Wait()
}

// Get returns a backend by name. The error wraps types.ErrBackendNotFound if it
// is not in the configuration.
func (c *Coordinator) Get(name string) (types.Backend, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	backend, ok := c.backends[name]
	if !ok {
		return nil, fmt.Errorf("%w: %s", types.ErrBackendNotFound, name)
	}
	return backend, nil
}

// List returns all backend names.
func (c *Coordinator) List() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()

	names := make([]string, 0, len(c.backends))
	for name := range c.backends {
		names = append(names, name)
	}
	return names
}

// WarnIgnoredSettings logs a warning for every instance setting that a pool
// sets but its backend ignores.
func (c *Coordinator) WarnIgnoredSettings(pools []config.PoolConfig) {
	for _, p := range pools {
		backend, err := c.Get(p.Backend)
		if err != nil {
			continue
		}
		for _, setting := range ignoredSettings(backend.InstanceSettings(), p.Instance) {
			c.log.Warn().
				Str("pool", p.Name).
				Str("backend", p.Backend).
				Str("type", string(backend.Type())).
				Str("setting", string(setting)).
				Msg("Backend ignores this instance setting")
		}
	}
}

// ignoredSettings returns the settings an instance sets that are not supported.
func ignoredSettings(supported []types.InstanceSetting, instance config.InstanceConfig) []types.InstanceSetting {
	var ignored []types.InstanceSetting
	for _, s := range []struct {
		name types.InstanceSetting
		set  bool
	}{
		{types.SettingArch, instance.Arch != ""},
		{types.SettingCPUs, instance.CPUs > 0},
		{types.SettingMemoryMB, instance.MemoryMB > 0},
		{types.SettingDiskGB, instance.DiskGB > 0},
		{types.SettingUserData, instance.UserData != ""},
	} {
		if s.set && !slices.Contains(supported, s.name) {
			ignored = append(ignored, s.name)
		}
	}
	return ignored
}
