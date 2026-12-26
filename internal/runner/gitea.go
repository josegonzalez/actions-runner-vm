package runner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/gitea"
	"github.com/josegonzalez/actions-runner-vm/internal/jobusage"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// giteaInstallScript downloads the gitea-runner build matching the instance
// architecture and checks it. Its arguments are those of installScript, but it only has a
// checksum for the runner that it reads from its input. It does nothing if that version
// is installed. Every failure is fatal, also for a single runner.
const giteaInstallScript = `#!/bin/bash
set -e
` + keepInputScript + findUserScript + `RUNNER_VERSION="$1"
case "$(uname -m)" in
  x86_64) RUNNER_ARCH=amd64 ;;
  aarch64|arm64) RUNNER_ARCH=arm64 ;;
  armv7l) RUNNER_ARCH=arm-7 ;;
  armv6l) RUNNER_ARCH=arm-6 ;;
  *) echo "unsupported architecture: $(uname -m)" >&2; exit 1 ;;
esac
RUNNER_URL="https://dl.gitea.com/gitea-runner/${RUNNER_VERSION}/gitea-runner-${RUNNER_VERSION}-linux-${RUNNER_ARCH}"
` + installDirScript + `if ! OUTPUT="$({ mkdir -p gitea-runner && cd gitea-runner; } 2>&1)"; then
  echo "could not create the directory $PWD/gitea-runner: $OUTPUT" >&2
  exit 1
fi
cd gitea-runner
if [ "$(./gitea-runner --version 2>/dev/null)" = "gitea-runner version v$RUNNER_VERSION" ]; then exit 0; fi
if [ "$5" = ask ]; then echo "download $RUNNER_ARCH"; exit 0; fi
trap 'rm -f download download.sha256' EXIT
if [ "$5" = input ]; then
  cat <&3 >download || exit 74
  WANT_SHA256="${4#"$RUNNER_ARCH:"}"
else
  curl -fsSL -o download "$RUNNER_URL" --proto "=https"
  curl -fsSL -o download.sha256 "$RUNNER_URL.sha256" --proto "=https"
  read -r WANT_SHA256 _ <download.sha256 || true
fi
read -r GOT_SHA256 _ <<<"$(sha256sum <download)"
if [ -z "$WANT_SHA256" ] || [ "$GOT_SHA256" != "$WANT_SHA256" ]; then
  echo "wrong checksum of $RUNNER_URL: expected $WANT_SHA256, got $GOT_SHA256" >&2
  [ "$5" != input ] || exit 75
  exit 1
fi
chmod 0755 download
mv -f download gitea-runner
`

// giteaStartScript starts gitea-runner in the background. It reads the .runner file
// from stdin to keep it out of process arguments, up to an empty line. gitea-runner replaces a tool cache in
// its environment, so it gets that in its configuration, which can refer to variables.
// The rest is as in startScript.
const giteaStartScript = `#!/bin/bash
set -e
` + startUserScript + `if [ -n "$ARVM_USER" ]; then
  cd "$ARVM_HOME/gitea-runner"
else
  cd /home/runner/gitea-runner 2>/dev/null || cd /root/gitea-runner
fi
rm -f .runner
(umask 077; while IFS= read -r LINE && [ -n "$LINE" ]; do printf '%s\n' "$LINE"; done >.runner)
# gitea-runner also writes to it
[ -z "$ARVM_USER" ] || chown "$ARVM_OWNER" .runner
RUNNER_LOG=` + runnerLogPath + `
{ : >"$RUNNER_LOG"; } 2>/dev/null || RUNNER_LOG=/dev/null
` + environmentScript + startProgramScript + `if [ -z "$ARVM_TOOL_CACHE" ] && make_tool_cache; then
  ARVM_TOOL_CACHE=/opt/hostedtoolcache
fi
ARVM_CONFIG=()
if [ -n "$ARVM_TOOL_CACHE" ]; then
  ARVM_VARIABLES+=("RUNNER_TOOL_CACHE=$ARVM_TOOL_CACHE")
  rm -f arvm.yaml
  printf '%s\n' 'runner: {envs: {RUNNER_TOOL_CACHE: "${RUNNER_TOOL_CACHE}"}}' >arvm.yaml
  [ -z "$ARVM_USER" ] || chown "$ARVM_OWNER" arvm.yaml
  ARVM_CONFIG=(--config arvm.yaml)
fi
(start_program ./gitea-runner "${ARVM_CONFIG[@]}" daemon) >"$RUNNER_LOG" 2>&1 </dev/null &
` + jobusage.Start + `&
`

const (
	// giteaSettle is how long Gitea may still be choosing a job for a runner after
	// it was disabled.
	giteaSettle = 2 * time.Second
	// giteaGather is how long runners can share the lists of jobs with the first
	// one that needs them.
	giteaGather = 10 * time.Second
	// giteaRemoveLimit and giteaDeregisterLimit limit the methods of the same name.
	giteaRemoveLimit     = 2 * time.Minute
	giteaDeregisterLimit = 20 * time.Second

	// giteaQuiet is how long Gitea must say that a disabled runner is not busy
	// before that counts, if the lists of jobs cannot be used. It is not reliable at
	// any single time, but a job makes the runner busy whenever it prints something,
	// and Gitea stops jobs after a few hours by default. Without this limit, a user
	// whose jobs make the lists unusable could keep runners from ever being deleted.
	giteaQuiet = 24 * time.Hour
	// giteaQuietGap is the longest time between two answers that count together.
	giteaQuietGap = 30 * time.Minute
)

// GiteaClient is an interface for the operations of gitea.Client.
type GiteaClient interface {
	GetRunner(ctx context.Context, id int64) (*gitea.Runner, error)
	DisableRunner(ctx context.Context, id int64) error
	DeleteRunner(ctx context.Context, id int64) error
	GetJob(ctx context.Context, repository string, id int64) (*gitea.Job, error)
	ListJobs(ctx context.Context, status string) (*gitea.JobList, error)
}

// giteaProvider answers what the manager needs to know. Gitea also removes a runner
// that has a job, and does not reliably say whether there is one.
type giteaProvider struct {
	client GiteaClient
	store  *store.Store
	log    *logging.Logger
	// These are shorter in tests
	settle, gather, limit time.Duration
	now                   func() time.Time

	mu    sync.Mutex
	open  *jobCheck // Other runners can still join it. May be nil
	quiet map[int64]quietTime
}

// quietTime is when Gitea said that a runner is not busy.
type quietTime struct{ first, last time.Time }

func newGiteaProvider(client GiteaClient, s *store.Store, log *logging.Logger) *giteaProvider {
	return &giteaProvider{
		client: client,
		store:  s,
		log:    log,
		settle: giteaSettle,
		gather: giteaGather,
		limit:  giteaRemoveLimit,
		now:    time.Now,
		quiet:  make(map[int64]quietTime),
	}
}

func (g *giteaProvider) disables() bool { return true }

// find returns a runner, or nil if Gitea does not have it. If another runner has its
// ID, Gitea was installed again or gitea.url has changed.
func (g *giteaProvider) find(ctx context.Context, name string, id int64) (*gitea.Runner, error) {
	runner, err := g.client.GetRunner(ctx, id)
	if errors.Is(err, gitea.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if runner.Name != name {
		return nil, nil
	}
	return runner, nil
}

func (g *giteaProvider) RunnerExists(ctx context.Context, name string, id int64) (exists, online bool, err error) {
	runner, err := g.find(ctx, name, id)
	if err != nil || runner == nil {
		return false, false, err
	}
	return true, runner.Online(), nil
}

func (g *giteaProvider) Deregister(ctx context.Context, name string, id int64) (types.Removal, error) {
	ctx, cancel := context.WithTimeout(ctx, giteaDeregisterLimit)
	defer cancel()
	runner, err := g.find(ctx, name, id)
	if err != nil {
		return "", err
	}
	if runner == nil {
		return types.RemovalUnknown, nil
	}
	return g.remove(ctx, id)
}

func (g *giteaProvider) remove(ctx context.Context, id int64) (types.Removal, error) {
	if err := g.client.DeleteRunner(ctx, id); err != nil {
		return "", err
	}
	return types.RemovalDone, nil
}

// RemoveUnlessBusy disables the runner, so that it gets no new job, and looks for
// one that it already has.
func (g *giteaProvider) RemoveUnlessBusy(ctx context.Context, name string, id int64) (types.Removal, error) {
	ctx, cancel := context.WithTimeout(ctx, g.limit)
	defer cancel()
	answer, err := g.removeUnlessBusy(ctx, name, id)
	if err == nil {
		g.mu.Lock()
		defer g.mu.Unlock()
		delete(g.quiet, id)
	}
	return answer, err
}

func (g *giteaProvider) removeUnlessBusy(ctx context.Context, name string, id int64) (types.Removal, error) {
	runner, err := g.find(ctx, name, id)
	switch {
	case err != nil:
		return "", err
	case runner == nil:
		return types.RemovalUnknown, nil
	case runner.Busy:
		return types.RemovalHasJob, nil
	}
	if err := g.client.DisableRunner(ctx, id); errors.Is(err, gitea.ErrNotFound) {
		return types.RemovalUnknown, nil
	} else if err != nil {
		return "", err
	}

	busy, unsure := g.listBusy(ctx)
	if busy[id] {
		return types.RemovalHasJob, nil
	}
	hasJob, err := g.hasStoredJob(ctx, name, id)
	if hasJob {
		return types.RemovalHasJob, nil
	}
	if err != nil && !errors.Is(err, gitea.ErrNotFound) {
		// arvm knows of a job, so it does not matter how long the runner was not busy
		return "", fmt.Errorf("cannot tell whether the last known job of Gitea runner %d is completed: %w", id, err)
	}
	if unsure == nil {
		unsure = err
	}

	// The lists can be old by now
	runner, err = g.find(ctx, name, id)
	switch {
	case err != nil:
		return "", err
	case runner == nil:
		return types.RemovalUnknown, nil
	case runner.Busy:
		return types.RemovalHasJob, nil
	}
	if unsure != nil {
		if g.quietFor(id) < giteaQuiet {
			return "", fmt.Errorf("cannot tell whether Gitea runner %d has a job: %w", id, unsure)
		}
		g.log.Warn().Err(unsure).Str("name", name).Dur("quiet", giteaQuiet).
			Msg("Removing a runner that was never busy for a long time, although the jobs in Gitea cannot be checked")
	}
	return g.remove(ctx, id)
}

// quietFor notes that a runner is not busy, and returns for how long that has been
// so.
func (g *giteaProvider) quietFor(id int64) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	quiet, ok := g.quiet[id]
	if !ok || now.Sub(quiet.last) > giteaQuietGap {
		quiet.first = now
	}
	quiet.last = now
	g.quiet[id] = quiet
	return now.Sub(quiet.first)
}

// hasStoredJob reports whether a runner has a stored job that Gitea does not say is
// completed, and that it did not give to another runner since. The lists do not have a
// job that is being canceled. The error is gitea.ErrNotFound if Gitea answered for all
// stored jobs, but does not have one. Gitea redirects from the old name of a repository
// that was renamed, until another one gets that name.
func (g *giteaProvider) hasStoredJob(ctx context.Context, name string, id int64) (bool, error) {
	r, err := g.store.GetRunnerByName(name)
	if err != nil {
		return false, fmt.Errorf("failed to load runner %s: %w", name, err)
	}
	jobs, err := g.store.ListUnfinishedJobs(config.ProviderGitea)
	if err != nil {
		return false, fmt.Errorf("failed to list unfinished jobs: %w", err)
	}
	var unsure error
	for _, stored := range jobs {
		if r == nil || stored.RunnerID.String != r.ID {
			continue
		}
		job, err := g.client.GetJob(ctx, stored.Repository.String, stored.GitHubJobID)
		if err != nil {
			if unsure == nil || !errors.Is(err, gitea.ErrNotFound) {
				unsure = err
			}
			continue
		}
		waitsAgain := job.Status == gitea.JobQueued && job.RunnerID == 0
		hasOther := job.RunnerID != 0 && job.RunnerID != id
		if job.Status != gitea.JobCompleted && !waitsAgain && !hasOther {
			return true, nil
		}
	}
	return false, unsure
}

// JobGivenBack forgets that a runner had a job, since Gitea took the job back from it.
// Gitea does that if the runner did not get the answer with the job. With forget, the
// record of the job is deleted, and the job is stored again when it starts. Otherwise the
// record ends without a result, since the ID now stands for another job. It would keep the
// runner, or get the result of that job. If arvm still has the runner, it can take another job, and the check of idle runners
// notices if it is gone.
func (m *Manager) JobGivenBack(runner string, event types.JobEvent, forget bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	job, err := m.store.GetJobOfRunner(event.Provider, event.RequestID, runner)
	if err != nil {
		return fmt.Errorf("failed to load job %d: %w", event.RequestID, err)
	}
	if job != nil && !job.CompletedAt.Valid {
		if forget {
			err = m.store.DeleteJob(job.ID)
		} else {
			// The metrics do not count it, since arvm does not know when it ended
			job.Status = "completed"
			job.CompletedAt = sql.NullTime{Time: time.Now(), Valid: true}
			err = m.store.UpdateJob(job)
		}
		if err != nil {
			return fmt.Errorf("failed to end job %d: %w", event.RequestID, err)
		}
	}
	r, err := m.store.GetRunner(runner)
	if err != nil {
		return fmt.Errorf("failed to load runner %s: %w", runner, err)
	}
	if r == nil || r.State != string(StateBusy) || r.CurrentJobID.Int64 != event.RequestID {
		return nil
	}
	if r.JobStoppedAt.Valid {
		// Otherwise it would count for the next job too
		if err := m.store.SetJobStopped(r.ID, "", time.Time{}); err != nil {
			return fmt.Errorf("failed to save runner %s: %w", r.ID, err)
		}
	}
	r.State = string(StateIdle)
	r.CurrentJobID = sql.NullInt64{}
	r.BusyAt = sql.NullTime{}
	if err := m.store.UpdateRunner(r); err != nil {
		return fmt.Errorf("failed to save runner %s: %w", r.ID, err)
	}
	m.log.Info().Str("runner", r.ID).Int64("job_id", event.RequestID).Msg("Gitea gave the job of a runner back")
	return nil
}

// jobCheck looks for the jobs of runners that were disabled at about the same time.
type jobCheck struct {
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{} // Closed at the end

	// These are protected by the provider's mutex
	waiting     int
	first, last time.Time // When runners joined

	// These are set before done is closed
	busy   map[int64]bool // Runners that have a job
	unsure error          // Why others may have one too
}

// listBusy returns the runners that have a job. With an error, others may have one
// too. The caller must have disabled its runner.
func (g *giteaProvider) listBusy(ctx context.Context) (busy map[int64]bool, unsure error) {
	g.mu.Lock()
	c := g.open
	if c == nil {
		c = &jobCheck{done: make(chan struct{}), first: time.Now(), busy: make(map[int64]bool)}
		// It must not end with the first of several runners
		c.ctx, c.cancel = context.WithTimeout(context.WithoutCancel(ctx), g.limit)
		g.open = c
		go g.run(c)
	}
	c.waiting++
	c.last = time.Now()
	g.mu.Unlock()

	select {
	case <-c.done:
		return c.busy, c.unsure
	case <-ctx.Done():
		g.mu.Lock()
		defer g.mu.Unlock()
		if c.waiting--; c.waiting == 0 {
			g.close(c)
			c.cancel()
		}
		return nil, ctx.Err()
	}
}

// close keeps other runners from joining. The caller holds the mutex.
func (g *giteaProvider) close(c *jobCheck) {
	if g.open == c {
		g.open = nil
	}
}

func (g *giteaProvider) run(c *jobCheck) {
	defer close(c.done)
	defer c.cancel()

	for {
		g.mu.Lock()
		left := g.settle - time.Since(c.last)
		if left <= 0 || time.Since(c.first) > g.gather {
			g.close(c)
		}
		g.mu.Unlock()
		if left <= 0 {
			break
		}
		select {
		case <-time.After(left):
		case <-c.ctx.Done():
			g.mu.Lock()
			g.close(c)
			g.mu.Unlock()
			c.unsure = c.ctx.Err()
			return
		}
	}

	// A single list can miss a job, see gitea.Client.ListJobs
	for range 2 {
		list, err := g.client.ListJobs(c.ctx, gitea.JobInProgress)
		if err != nil {
			c.unsure = err
			return
		}
		for _, job := range list.Jobs {
			c.busy[job.RunnerID] = true
		}
		if n := len(list.Skipped); n > 0 {
			c.unsure = fmt.Errorf("the list lacks %d jobs: %w", n, list.Skipped[0])
		}
		if list.Incomplete != nil {
			c.unsure = list.Incomplete
		}
		if c.unsure != nil {
			return
		}
	}
}
