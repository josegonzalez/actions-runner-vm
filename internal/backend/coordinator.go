package backend

import (
	"context"
	"fmt"
	"sync"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/docker"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/incus"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/lxd"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/orbstack"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// Coordinator manages multiple backends.
type Coordinator struct {
	backends map[string]types.Backend
	log      *logging.Logger
	mu       sync.RWMutex
}

// NewCoordinator creates a new backend coordinator.
func NewCoordinator(configs []config.BackendConfig, log *logging.Logger) (*Coordinator, error) {
	c := &Coordinator{
		backends: make(map[string]types.Backend),
		log:      log,
	}

	for _, cfg := range configs {
		backend, err := c.createBackend(cfg)
		if err != nil {
			return nil, fmt.Errorf("failed to create backend %s: %w", cfg.Name, err)
		}
		c.backends[cfg.Name] = backend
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

// Get returns a backend by name.
func (c *Coordinator) Get(name string) (types.Backend, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	backend, ok := c.backends[name]
	if !ok {
		return nil, fmt.Errorf("backend not found: %s", name)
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
