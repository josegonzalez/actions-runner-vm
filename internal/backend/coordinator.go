package backend

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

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

const (
	// InitializeLimit is how long a backend can take to be initialized.
	InitializeLimit = 30 * time.Second
	// minRetry and maxRetry are the shortest and longest time until arvm tries again
	// to initialize a backend.
	minRetry = 10 * time.Second
	maxRetry = 5 * time.Minute
)

// Coordinator manages multiple backends.
type Coordinator struct {
	backends        map[string]types.Backend
	maintainers     []maintainer
	checkers        map[string]checker
	finders         map[string]finder
	disks           map[string]*disk // Backends with min_free_disk_gb
	log             *logging.Logger
	initializeLimit time.Duration
	diskInterval    time.Duration
	diskLimit       time.Duration

	mu     sync.RWMutex // Protects states
	states map[string]state
}

// state says how far a backend can be used. Before Initialize, all are available.
type state int

const (
	available   state = iota
	unavailable       // Must not be asked for anything
	returning         // Works, but its pools do not get runners yet
)

// maintainer is a backend with work to do in the background.
type maintainer interface {
	// Maintain works until ctx ends.
	Maintain(ctx context.Context)
}

// checker is a backend whose Initialize changes the host or says too little.
type checker interface {
	// Check looks for reasons why Initialize would fail, and changes nothing.
	Check(ctx context.Context) error
}

// finder is a backend whose pools can use networks or profiles that must exist.
type finder interface {
	// Find returns an error if a pool cannot use a name as its instance.network or as
	// one of its instance.profiles. It changes nothing.
	Find(ctx context.Context, setting types.InstanceSetting, name string) error
}

// NewCoordinator creates a new backend coordinator. The operations on its
// backends are counted in m.
func NewCoordinator(configs []config.BackendConfig, m *metrics.Metrics, log *logging.Logger) (*Coordinator, error) {
	c := &Coordinator{
		backends:        make(map[string]types.Backend),
		checkers:        make(map[string]checker),
		finders:         make(map[string]finder),
		disks:           make(map[string]*disk),
		log:             log,
		initializeLimit: InitializeLimit,
		diskInterval:    diskInterval,
		diskLimit:       diskLimit,
		states:          make(map[string]state),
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
		if ck, ok := backend.(checker); ok {
			c.checkers[cfg.Name] = ck
		}
		if f, ok := backend.(finder); ok {
			c.finders[cfg.Name] = f
		}
		if r, ok := backend.(diskReader); ok && cfg.MinFreeDiskGB > 0 {
			c.disks[cfg.Name] = &disk{reader: r, min: uint64(cfg.MinFreeDiskGB) * gib, reading: make(chan struct{}, 1)}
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

// Initialize initializes all backends at the same time. Those that do not work are
// unavailable until Retry succeeds. It only fails if none works.
func (c *Coordinator) Initialize(ctx context.Context) error {
	names := c.List()
	slices.Sort(names)
	errs := make([]error, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		c.setState(name, unavailable)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if errs[i] = c.initialize(ctx, name); errs[i] == nil {
				c.setState(name, available)
			}
		}()
	}
	wg.Wait()

	if len(names) > 0 && !slices.Contains(errs, nil) {
		return errors.Join(errs...)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for i, err := range errs {
		if err != nil {
			c.log.Error().Err(err).Str("backend", names[i]).Msg("Backend is unavailable, starting without it")
		}
	}
	return nil
}

// Check returns an error if a backend cannot be initialized, without changing
// anything. Only a backend with a check of its own can still fail afterwards.
func (c *Coordinator) Check(ctx context.Context, name string) error {
	if ck, ok := c.checkers[name]; ok {
		return ck.Check(ctx)
	}
	backend, err := c.Get(name)
	if err != nil {
		return err
	}
	return backend.Initialize(ctx)
}

// Find returns an error if the pools of a backend cannot use a name for a setting, which
// is instance.network or instance.profiles. A backend that ignores the setting has none.
func (c *Coordinator) Find(ctx context.Context, backend string, setting types.InstanceSetting, name string) error {
	f, ok := c.finders[backend]
	if !ok || !slices.Contains(c.backends[backend].InstanceSettings(), setting) {
		return nil
	}
	return f.Find(ctx, setting, name)
}

// initialize makes one attempt to initialize a backend.
func (c *Coordinator) initialize(ctx context.Context, name string) error {
	backend := c.backends[name]
	c.log.Info().Str("backend", name).Str("type", string(backend.Type())).Msg("Initializing backend")
	limited, cancel := context.WithTimeout(ctx, c.initializeLimit)
	defer cancel()
	err := backend.Initialize(limited)
	if err == nil {
		return nil
	}
	if limited.Err() != nil && ctx.Err() == nil {
		err = fmt.Errorf("took longer than %s: %w", c.initializeLimit, err)
	}
	return fmt.Errorf("failed to initialize backend %s: %w", name, err)
}

// Retry initializes the unavailable backends again until they work. Once one does,
// it can be used, and prepare is called. Its pools only get runners after that. Retry
// returns when all backends are available, or when ctx has ended and nothing that it
// started is left.
func (c *Coordinator) Retry(ctx context.Context, prepare func(ctx context.Context, name string)) {
	var wg sync.WaitGroup
	for _, name := range c.List() {
		if c.Available(name) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.retry(ctx, name, prepare)
		}()
	}
	wg.Wait()
}

func (c *Coordinator) retry(ctx context.Context, name string, prepare func(ctx context.Context, name string)) {
	for delay := minRetry; ; {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		err := c.initialize(ctx, name)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			break
		}
		delay = min(delay*2, maxRetry)
		c.log.Error().Err(err).Str("backend", name).Dur("delay", delay).Msg("Backend is still unavailable, trying again later")
	}

	c.setState(name, returning)
	prepare(ctx, name)
	if ctx.Err() != nil {
		return
	}
	c.setState(name, available)
	c.log.Info().Str("backend", name).Msg("Backend is available now")
}

func (c *Coordinator) setState(name string, s state) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.states[name] = s
}

func (c *Coordinator) state(name string) state {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.states[name]
}

// Available reports whether the pools of a backend can get runners.
func (c *Coordinator) Available(name string) bool {
	return c.state(name) == available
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
// is not in the configuration, and types.ErrBackendUnavailable if it does not work.
func (c *Coordinator) Get(name string) (types.Backend, error) {
	backend, err := c.Configured(name)
	if err != nil {
		return nil, err
	}
	if c.state(name) == unavailable {
		return nil, fmt.Errorf("backend %s is %w", name, types.ErrBackendUnavailable)
	}
	return backend, nil
}

// Configured is like Get, but also returns a backend that is unavailable. Only use it
// for what does not ask the backend's host, or in a command, which does not initialize
// backends and so does not know whether they work.
func (c *Coordinator) Configured(name string) (types.Backend, error) {
	backend, ok := c.backends[name]
	if !ok {
		return nil, fmt.Errorf("%w: %s", types.ErrBackendNotFound, name)
	}
	return backend, nil
}

// List returns all backend names.
func (c *Coordinator) List() []string {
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
		backend, err := c.Configured(p.Backend)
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
		{types.SettingDiskMBPerSecond, instance.DiskMBPerSecond > 0},
		{types.SettingNetworkMbitPerSecond, instance.NetworkMbitPerSecond > 0},
		{types.SettingNetwork, instance.Network != ""},
		{types.SettingProfiles, len(instance.Profiles) > 0},
		{types.SettingPidsLimit, instance.PidsLimit > 0},
		{types.SettingShmMB, instance.ShmMB > 0},
	} {
		if s.set && !slices.Contains(supported, s.name) {
			ignored = append(ignored, s.name)
		}
	}
	return ignored
}
