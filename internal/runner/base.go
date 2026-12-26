package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

const (
	// baseTimeFormat is how the name of a base has the time of its build.
	baseTimeFormat = "200601021504"
	// rebuildDelay is how long a base is not rebuilt after a build failed.
	rebuildDelay = time.Hour
)

var baseNameRe = regexp.MustCompile(`^` + regexp.QuoteMeta(types.BasePrefix) + `([0-9a-f]{12})\.([0-9]{12})$`)

// baseLimits are the time limits of what bases need. Each is enforced with a
// context, so that a command that hangs ends too.
type baseLimits struct {
	build  time.Duration // Building a base, without the setup script
	ready  time.Duration // Until a new machine is ready
	clone  time.Duration // Listing, choosing and cloning, which hold the lock
	remove time.Duration // Listing at startup, and deleting a base
	docker time.Duration // Until Docker answers in a base's build or a clone
	reload time.Duration // Until Docker uses a changed configuration
	poll   time.Duration // Time between attempts to reach Docker
}

// bases builds the machines that runners are cloned from, chooses one for each
// runner and deletes those that are no longer needed.
type bases struct {
	m       *Manager
	maxAges map[string]time.Duration // By backend, only those with cloning
	limits  baseLimits
	now     func() time.Time

	// lock keeps a base from being deleted between being chosen and cloned.
	// Cloning holds it for reading and deleting a base for writing. All
	// backends share it, since they can share bases.
	lock sync.RWMutex

	mu     sync.Mutex // Protects the fields below. Never held while waiting
	states map[string]*baseState
	// started has the builds that this arvm has started, by the end of their names
	started map[string]bool
}

// baseState is what is known about the builds of one hash.
type baseState struct {
	running  *baseBuild // nil if there is none
	built    int        // Number of builds that succeeded
	failure  error      // Error of the last build, nil if it succeeded
	failedAt time.Time
}

// baseSpec is an instance and the provider whose runner it has. The runners of two
// providers never share a base.
type baseSpec struct {
	types.InstanceSpec
	provider string
}

// baseBuild is a build that runners can wait for.
type baseBuild struct {
	done chan struct{} // Closed when the build has ended
	err  error         // Set before done is closed
}

func newBases(m *Manager, maxAges map[string]time.Duration) *bases {
	return &bases{
		m:       m,
		maxAges: maxAges,
		limits: baseLimits{
			build:  30 * time.Minute,
			ready:  5 * time.Minute,
			clone:  5 * time.Minute,
			remove: 30 * time.Second,
			docker: 2 * time.Minute,
			// On a busy host, Docker needed up to 12 seconds. A base that misses the mirror is
			// only built again after an hour
			reload: 30 * time.Second,
			poll:   time.Second,
		},
		now:    time.Now,
		states: make(map[string]*baseState),

		started: make(map[string]bool),
	}
}

// enabled reports whether the runners of a backend are clones.
func (s *bases) enabled(backend string) bool {
	_, ok := s.maxAges[backend]
	return ok
}

// create creates the instance of a runner by cloning a base, which it builds
// first if there is none. created is when the runner was.
func (s *bases) create(ctx context.Context, b types.Backend, backend, runnerID string, created time.Time, spec baseSpec) (*types.Instance, error) {
	hash, err := s.hash(b, spec)
	if err != nil {
		return nil, err
	}

	for waited := false; ; waited = true {
		// Building can take longer than the record of a deleted runner is kept
		if err := s.m.checkProvisioning(runnerID); err != nil {
			return nil, err
		}

		built := s.built(hash)
		base, instance, err := s.cloneNewest(ctx, b, backend, hash, runnerID, spec)
		if base != "" {
			if err := s.m.instanceCreated(runnerID, err); err != nil {
				return nil, err
			}
			return instance, nil
		}
		if err != nil {
			return nil, err
		}
		if waited {
			return nil, fmt.Errorf("base %s is gone although it was just built", hash)
		}
		if err := s.wait(ctx, b, backend, hash, runnerID, created, built, spec); err != nil {
			return nil, err
		}
	}
}

// cloneNewest clones the newest base with a hash. It returns the name of that
// base, which is empty if nothing was cloned because there is none or because
// of an error. If the base is too old, a new one is built in the background.
func (s *bases) cloneNewest(ctx context.Context, b types.Backend, backend, hash, runnerID string, spec baseSpec) (string, *types.Instance, error) {
	cloner, err := asCloner(b)
	if err != nil {
		return "", nil, err
	}

	s.lock.RLock()
	defer s.lock.RUnlock()
	cloneCtx, cancel := context.WithTimeout(ctx, s.limits.clone)
	defer cancel()

	names, err := cloner.ListBases(cloneCtx)
	if err != nil {
		return "", nil, fmt.Errorf("failed to list bases: %w", err)
	}
	base, builtAt := newestBase(names, hash)
	if base == "" {
		return "", nil, nil
	}
	creating, err := s.m.claimInstance(cloneCtx, runnerID, spec.Name)
	if err != nil {
		return "", nil, err
	}
	if s.now().Sub(builtAt) > s.maxAge(backend, hash) {
		s.rebuild(ctx, b, backend, hash, spec)
	}

	instance, err := cloner.Clone(creating, base, spec.InstanceSpec)
	if err != nil {
		return base, nil, fmt.Errorf("failed to clone %s: %w", base, err)
	}
	return base, instance, nil
}

// built returns how many builds of a base have succeeded.
func (s *bases) built(hash string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state(hash).built
}

// state returns the state of a hash. The caller holds the mutex.
func (s *bases) state(hash string) *baseState {
	if s.states[hash] == nil {
		s.states[hash] = &baseState{}
	}
	return s.states[hash]
}

// wait waits until a base is built, and starts the build unless there is one.
// It returns the error of a build that failed after the runner was created.
// built is the number of builds before the caller looked for a base.
func (s *bases) wait(ctx context.Context, b types.Backend, backend, hash, runnerID string, created time.Time, built int, spec baseSpec) error {
	build, started, err := s.join(ctx, b, backend, hash, runnerID, created, built, spec)
	if err != nil || build == nil {
		return err
	}
	if !started {
		s.m.addLog(runnerID, logLevelSetup, fmt.Sprintf("Waiting for base %s, which is being built\n", hash))
	}
	select {
	case <-build.done:
		return build.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// join returns the build that a runner has to wait for, and whether it started
// it. The build is nil if one succeeded since the caller looked for a base.
func (s *bases) join(ctx context.Context, b types.Backend, backend, hash, runnerID string, created time.Time, built int, spec baseSpec) (build *baseBuild, started bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	state := s.state(hash)
	switch {
	case state.running != nil:
		return state.running, false, nil
	case state.failure != nil && !created.After(state.failedAt):
		return nil, false, state.failure
	case state.built != built:
		return nil, false, nil
	}
	return s.start(ctx, b, backend, hash, spec, func(output string) {
		s.m.addLog(runnerID, logLevelSetup, output)
	}), true, nil
}

// rebuild builds a new base in the background, unless one is being built or a
// build failed recently.
func (s *bases) rebuild(ctx context.Context, b types.Backend, backend, hash string, spec baseSpec) {
	s.mu.Lock()
	defer s.mu.Unlock()

	state := s.state(hash)
	if state.running != nil || (state.failure != nil && s.now().Sub(state.failedAt) < rebuildDelay) {
		return
	}
	s.start(ctx, b, backend, hash, spec, func(output string) {
		if output = strings.TrimSpace(cleanOutput(output)); output != "" {
			s.m.log.Info().Str("base", hash).Str("output", output).Msg("Output of the base's build")
		}
	})
}

// start starts a build. ctx must be the server's context, since the build does
// not end with the runner that needed it. The caller holds the mutex, and is
// itself tracked by the manager's wait group.
func (s *bases) start(ctx context.Context, b types.Backend, backend, hash string, spec baseSpec, logOutput func(output string)) *baseBuild {
	build := &baseBuild{done: make(chan struct{})}
	s.state(hash).running = build

	s.m.wg.Add(1)
	go func() {
		defer s.m.wg.Done()

		start := time.Now()
		s.m.log.Info().Str("base", hash).Str("backend", backend).Msg("Building base")
		err := s.build(ctx, b, hash, spec, logOutput)
		if err != nil {
			// It can have the output of a script
			s.m.log.Error().Str("error", shorten(cleanOutput(err.Error()))).Str("base", hash).Str("backend", backend).Msg("Failed to build base")
		} else {
			s.m.log.Info().Str("base", hash).Str("backend", backend).Dur("duration", time.Since(start)).Msg("Base built")
		}
		s.finish(ctx, backend, hash, build, err)

		if err == nil && ctx.Err() == nil {
			s.removeOlder(ctx, b, hash)
		}
	}()
	return build
}

// finish records the result of a build and wakes the runners that wait for it.
func (s *bases) finish(ctx context.Context, backend, hash string, build *baseBuild, err error) {
	result := err
	if err != nil && ctx.Err() != nil {
		// A killed command only reports its signal
		result = context.Canceled
	}
	s.m.metrics.BaseBuilt(backend, result)

	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.state(hash)
	state.running, state.failure = nil, err
	if err != nil {
		state.failedAt = s.now()
	} else {
		state.built++
	}
	build.err = err
	close(build.done)
}

// build builds a base under a temporary name, so that an interrupted build is
// never cloned. Limits are left to the clones, which can share a base then.
func (s *bases) build(ctx context.Context, b types.Backend, hash string, spec baseSpec, logOutput func(output string)) (err error) {
	cloner, err := asCloner(b)
	if err != nil {
		return err
	}
	suffix := hash + "." + s.now().UTC().Format(baseTimeFormat)
	spec.Name = types.BuildPrefix + suffix
	s.mu.Lock()
	s.started[suffix] = true
	s.mu.Unlock()
	spec.CPUs, spec.MemoryMB, spec.DiskGB = 0, 0, 0

	limit := s.limits.build
	if spec.SetupScript != "" {
		limit += s.m.limits.setup
	}
	buildCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	defer func() {
		if err == nil {
			return
		}
		if ctx.Err() == nil && buildCtx.Err() != nil {
			err = fmt.Errorf("took longer than %s: %w", limit, err)
		}
		err = fmt.Errorf("failed to build base %s: %w", hash, err)
		if deleteErr := s.m.deleteMachine(ctx, b, spec.Name); deleteErr != nil {
			s.m.log.Warn().Err(deleteErr).Str("name", spec.Name).Msg("Failed to delete the machine of a failed build")
		}
	}()

	instance, err := b.Create(buildCtx, spec.InstanceSpec)
	if err != nil {
		return fmt.Errorf("failed to create instance: %w", err)
	}
	// The files may have changed before the backend read the user data
	if current, err := s.hash(b, spec); err != nil {
		return err
	} else if current != hash {
		return errBaseFilesChanged
	}
	if err := s.waitForReady(buildCtx, b, instance.ID); err != nil {
		return err
	}
	unchecked := false
	installOutput := func(output string) {
		unchecked = unchecked || strings.Contains(output, uncheckedLine)
		logOutput(output)
	}
	if err := s.m.installRunner(buildCtx, b, instance.ID, s.m.software(spec.provider), spec.User, spec.DockerMirror, spec.Nested, true, installOutput); err != nil {
		return fmt.Errorf("failed to install runner: %w", err)
	}
	if unchecked {
		s.m.log.Warn().Str("base", types.BasePrefix+suffix).
			Msg("The download of the Actions runner in this base was not checked, since its checksum is not known. All clones use it until the base is built again")
	}
	if spec.Nested {
		// All clones would lack a Docker that works
		if err := s.waitForDocker(buildCtx, b, instance.ID); err != nil {
			return err
		}
	}
	if spec.SetupScript != "" {
		script, err := ReadSetupScript(spec.SetupScript)
		if err != nil {
			return fmt.Errorf("failed to read setup_script: %w", err)
		}
		if current, err := s.hashWith(b, spec, script); err != nil {
			return err
		} else if current != hash {
			return errBaseFilesChanged
		}
		if err := s.m.runSetupScript(buildCtx, b, instance.ID, script, logOutput); err != nil {
			return err
		}
	}
	if err := s.m.giveToUser(buildCtx, b, instance.ID, spec.User, s.m.software(spec.provider), "", logOutput); err != nil {
		return err
	}
	if err := cloner.SealBase(buildCtx, spec.Name, types.BasePrefix+suffix); err != nil {
		return fmt.Errorf("failed to seal base: %w", err)
	}
	return nil
}

// waitForReady waits until a base's build or a clone is ready.
func (s *bases) waitForReady(ctx context.Context, b types.Backend, instanceID string) error {
	ctx, cancel := context.WithTimeout(ctx, s.limits.ready)
	defer cancel()
	if err := b.WaitForReady(ctx, instanceID, s.limits.ready); err != nil {
		return fmt.Errorf("instance not ready: %w", err)
	}
	return nil
}

// waitForClone waits until a clone can run a job. It accepts commands before it
// has finished booting, so its Docker daemon may not have started by then.
func (s *bases) waitForClone(ctx context.Context, b types.Backend, instanceID string, nested bool) error {
	if err := s.waitForReady(ctx, b, instanceID); err != nil {
		return err
	}
	if !nested {
		return nil
	}
	return s.waitForDocker(ctx, b, instanceID)
}

// waitForDocker waits until the Docker daemon of an instance answers.
func (s *bases) waitForDocker(ctx context.Context, b types.Backend, instanceID string) error {
	dockerCtx, cancel := context.WithTimeout(ctx, s.limits.docker)
	defer cancel()
	var last error
	for {
		result, err := b.Exec(dockerCtx, instanceID, []string{"docker", "info"}, nil)
		switch {
		case err == nil && result.ExitCode == 0:
			return nil
		case err == nil:
			last = fmt.Errorf("exit code %d: %s", result.ExitCode, result.Stderr)
		case dockerCtx.Err() == nil || last == nil:
			last = err
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-dockerCtx.Done():
			// Both can have ended by now, but only one of them is the reason
			if err := ctx.Err(); err != nil {
				return err
			}
			return types.TimeLimit(fmt.Errorf("docker did not start within %s: %w", s.limits.docker, last))
		case <-time.After(s.limits.poll):
		}
	}
}

// cleanup deletes what earlier runs of arvm left behind: unfinished builds,
// bases that no pool uses and all but the newest base of each hash. It only
// logs errors, since the next startup tries again. Backends that do not work follow
// when they do.
func (s *bases) cleanup(ctx context.Context) {
	s.cleanupOf(ctx, slices.Sorted(maps.Keys(s.maxAges))...)
}

// cleanupOf is cleanup for some backends. They can share machines with others that are
// in use, so it leaves the builds that this arvm has started and what came of them.
func (s *bases) cleanupOf(ctx context.Context, backends ...string) {
	// A base whose hash is not known to be unused is kept
	used, complete := make(map[string]bool), true
	for _, p := range s.m.poolMgr.Snapshot() {
		if !s.enabled(p.Config.Backend) {
			continue
		}
		hash, err := s.poolHash(p.Config)
		if err != nil {
			s.m.log.Error().Err(err).Str("pool", p.Config.Name).Msg("Failed to find out which base a pool uses")
			complete = false
			continue
		}
		used[hash] = true
	}

	// Backends can share machines, so the same name may be listed twice
	seen := make(map[string]bool)
	for _, backend := range backends {
		b, names, err := s.list(ctx, backend)
		if errors.Is(err, types.ErrBackendUnavailable) {
			continue
		}
		if err != nil {
			s.m.log.Error().Err(err).Str("backend", backend).Msg("Failed to list bases")
			continue
		}
		for _, name := range names {
			if seen[name] {
				continue
			}
			seen[name] = true

			unneeded := strings.HasPrefix(name, types.BuildPrefix)
			if hash, _, ok := parseBase(name); ok {
				newest, _ := newestBase(names, hash)
				unneeded = name != newest || (complete && !used[hash])
			}
			if unneeded && !s.startedHere(name) {
				s.remove(ctx, b, name)
			}
		}
	}
}

// startedHere reports whether this arvm has started the build of a machine.
func (s *bases) startedHere(name string) bool {
	suffix := strings.TrimPrefix(strings.TrimPrefix(name, types.BuildPrefix), types.BasePrefix)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started[suffix]
}

func (s *bases) list(ctx context.Context, backend string) (types.Backend, []string, error) {
	b, err := s.m.backends.Get(backend)
	if err != nil {
		return nil, nil, err
	}
	cloner, err := asCloner(b)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, s.limits.remove)
	defer cancel()
	names, err := cloner.ListBases(ctx)
	return b, names, err
}

// removeOlder deletes all but the newest base with a hash.
func (s *bases) removeOlder(ctx context.Context, b types.Backend, hash string) {
	cloner, err := asCloner(b)
	if err != nil {
		return
	}
	listCtx, cancel := context.WithTimeout(ctx, s.limits.remove)
	defer cancel()
	names, err := cloner.ListBases(listCtx)
	if err != nil {
		s.m.log.Error().Err(err).Str("base", hash).Msg("Failed to list bases")
		return
	}
	newest, _ := newestBase(names, hash)
	for _, name := range names {
		if h, _, ok := parseBase(name); ok && h == hash && name != newest {
			s.remove(ctx, b, name)
		}
	}
}

// remove deletes a base or an unfinished build, once no runner is being cloned.
// It only logs errors.
func (s *bases) remove(ctx context.Context, b types.Backend, name string) {
	s.lock.Lock()
	defer s.lock.Unlock()
	ctx, cancel := context.WithTimeout(ctx, s.limits.remove)
	defer cancel()

	s.m.log.Info().Str("name", name).Msg("Deleting base")
	if err := b.Delete(ctx, name, true); err != nil {
		s.m.log.Error().Err(err).Str("name", name).Msg("Failed to delete base")
	}
}

// maxAge returns the age after which a base is rebuilt. Backends can share a
// base, and then the shortest of their ages applies.
func (s *bases) maxAge(backend, hash string) time.Duration {
	age := s.maxAges[backend]
	for _, p := range s.m.poolMgr.Snapshot() {
		other, ok := s.maxAges[p.Config.Backend]
		if !ok || other >= age {
			continue
		}
		if h, err := s.poolHash(p.Config); err == nil && h == hash {
			age = other
		}
	}
	return age
}

func (s *bases) poolHash(p config.PoolConfig) (string, error) {
	b, err := s.m.backends.Configured(p.Backend)
	if err != nil {
		return "", err
	}
	return s.hash(b, baseSpec{instanceSpec("", p), p.Provider})
}

// hash identifies the bases that instances with a spec can be cloned from. It
// covers everything that a base contains, but not the limits, which are set on
// each clone.
func (s *bases) hash(b types.Backend, spec baseSpec) (string, error) {
	script, err := ReadSetupScript(spec.SetupScript)
	if err != nil {
		return "", fmt.Errorf("failed to read setup_script: %w", err)
	}
	return s.hashWith(b, spec, script)
}

// hashWith is like hash, but gets the contents of the setup script, or nil.
func (s *bases) hashWith(b types.Backend, spec baseSpec, script []byte) (string, error) {
	cloner, err := asCloner(b)
	if err != nil {
		return "", err
	}
	key, err := cloner.BaseKey(spec.InstanceSpec)
	if err != nil {
		return "", err
	}
	content := []any{key, spec.Nested, s.m.software(spec.provider).version}
	if spec.provider == config.ProviderGitea {
		// Not for GitHub, whose bases would all be built again otherwise
		content = append(content, spec.provider)
	}
	if script != nil {
		// Not without one either
		content = append(content, script)
	}
	if spec.User != config.RootUser {
		// Not for root, which ran all jobs before there was a choice
		content = append(content, map[string]string{"user": spec.User})
	}
	if spec.DockerMirror != "" {
		// Not without one, like the script
		content = append(content, map[string]string{"docker_mirror": spec.DockerMirror})
	}
	data, err := json.Marshal(content)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:12], nil
}

func asCloner(b types.Backend) (types.Cloner, error) {
	if cloner, ok := b.(types.Cloner); ok {
		return cloner, nil
	}
	return nil, errors.New("the backend does not support cloning")
}

// parseBase returns the hash and build time in the name of a base.
func parseBase(name string) (hash string, builtAt time.Time, ok bool) {
	match := baseNameRe.FindStringSubmatch(name)
	if match == nil {
		return "", time.Time{}, false
	}
	builtAt, err := time.Parse(baseTimeFormat, match[2])
	return match[1], builtAt, err == nil
}

// newestBase returns the newest base with a hash, or an empty name.
func newestBase(names []string, hash string) (newest string, builtAt time.Time) {
	for _, name := range names {
		h, at, ok := parseBase(name)
		if ok && h == hash && (newest == "" || at.After(builtAt)) {
			newest, builtAt = name, at
		}
	}
	return newest, builtAt
}
