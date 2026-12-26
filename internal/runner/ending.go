package runner

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/naming"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/hide"
	"github.com/josegonzalez/actions-runner-vm/internal/jobusage"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// maxDiagBytes limits how much of each file in _diag is kept.
const maxDiagBytes = 64 << 10

// runnerDirs are the directories in which GitHub's runner can be, as in startScript.
var runnerDirs = []string{"/home/runner/actions-runner", "/root/actions-runner"}

// Results of a job. A job is abandoned if its runner stopped reporting to GitHub.
const (
	resultSucceeded = "succeeded"
	resultAbandoned = "abandoned"
	resultFailed    = "failed"
)

// ending is what arvm knows about how a runner ended, until its record is deleted.
type ending struct {
	// lost is set if arvm deletes the runner without having seen a job end on it,
	// although nobody asked for that.
	lost bool
	// untouched is set until arvm tries to delete the instance, which can stop it.
	untouched bool
	// free is set if the runner was deleted before it got a job. mayHaveJob is set if it
	// got one, or if its provider does not know it, which is also so after a job.
	free, mayHaveJob bool
}

// noteJob notes that a runner has a job, or that it may have had one. The caller holds
// the mutex.
func (m *Manager) noteJob(id string) {
	e := m.endings[id]
	e.mayHaveJob = true
	m.endings[id] = e
}

// noteFree notes that a runner without a job is being deleted. It reports whether that
// is certain. The caller holds the mutex.
func (m *Manager) noteFree(r *store.Runner) bool {
	e := m.endings[r.ID]
	switch State(r.State) {
	case StatePending, StateProvisioning, StateRegistering, StateIdle:
		e.free = !e.mayHaveJob && !r.JobEndedAt.Valid
	default:
		return false
	}
	m.endings[r.ID] = e
	return e.free
}

// jobIsOver reports whether a runner whose instance is gone had no job, or one whose end
// its provider reported. Otherwise the provider's number of jobs can still include it, and
// looking for missing runners would create one that nobody needs. After a restart, only
// the reported end is known for a terminating runner. The caller holds the mutex.
func (m *Manager) jobIsOver(r *store.Runner) bool {
	e := m.endings[r.ID]
	return r.JobEndedAt.Valid || !e.mayHaveJob && (e.free || r.State == string(StateFailed))
}

// lose notes that a runner is lost, unless arvm has stopped its job. The caller holds
// the mutex.
func (m *Manager) lose(id string) {
	r, err := m.store.GetRunner(id)
	if err != nil {
		m.log.Error().Err(err).Str("runner", id).Msg("Failed to load runner")
	} else if r != nil && r.JobStoppedAt.Valid {
		return
	}
	e := m.endings[id]
	e.lost = true
	m.endings[id] = e
}

// succeeded notes that the job of a runner succeeded, so that the runner was not
// lost and its own logs are not kept. The message can arrive after a check has already
// deleted the runner, for example if the job ended while arvm was stopped. The caller
// holds the mutex.
func (m *Manager) succeeded(r *store.Runner, name string) error {
	id := naming.RunnerIDPrefix(name)
	if r != nil {
		id = r.ID
		if e, ok := m.endings[id]; ok {
			e.lost = false
			m.endings[id] = e
		}
	}
	if id == "" {
		return nil
	}
	if err := m.store.DeleteRunnerLogs(id, logLevelDiag); err != nil {
		return fmt.Errorf("failed to delete the logs of runner %s: %w", id, err)
	}
	return nil
}

// setUntouched notes whether arvm may have stopped the instance of a runner. The
// caller holds the mutex.
func (m *Manager) setUntouched(id string, untouched bool) {
	e := m.endings[id]
	e.untouched = untouched
	m.endings[id] = e
}

// endScript prints what is left of a runner before its instance is deleted: first a
// line with numbers, then one with what the job used, which can be empty, and then the
// end of the runner's output and of its newest Runner_ and Worker_ logs, without anything
// in between. The numbers are the position and the size of the output, how many processes
// were killed for lack of memory, and the position and the size of both logs. Its
// arguments are the file with the output, the most bytes of it, the file with the counter
// of the kernel, the most bytes of each log, the file with what the job used, the kind of
// the instance as for that file, and the directories in which the runner can be. Without
// any, it does not read the logs.
//
// It adds the present CPU time to what the job used, but only soon after the runner has
// ended. Later, it would count what else happened in the instance.
const endScript = jobusage.ReadCPU + `output=$1 most=$2 counter=$3 most_log=$4 usage_file=$5 kind=$6
shift 6
used=
if [ -f "$usage_file" ]; then
  used=$(head -c 100 "$usage_file")
  if [ -n "$used" ] && [ -n "$(find "$usage_file" -mmin -1 2>/dev/null)" ]; then
    now=$(read_cpu "$kind" 2>/dev/null | head -c 100)
    used="$used${now:+ $now}"
  fi
fi
case $used in *[!0-9\ -]*) used= ;; esac
range() {
  start=0 size=0
  [ -f "$1" ] || return 0
  size=$(wc -c <"$1") || exit 1
  if [ "$size" -gt "$2" ]; then start=$((size - $2)); fi
  size=$((size - start))
}
newest() {
  file=
  [ -n "$diag" ] || return 0
  for f in "$diag/$1"_*.log; do
    if [ -f "$f" ]; then file=$f; fi
  done
}
show() {
  if [ "$3" -gt 0 ]; then tail -c "+$(($2 + 1))" "$1" | head -c "$3"; fi
}
diag=
for dir; do
  if [ -d "$dir/_diag" ]; then diag=$dir/_diag; break; fi
done
killed=0
if [ -r "$counter" ]; then
  while read -r name value _; do
    if [ "$name" = oom_kill ]; then
      case $value in *[!0-9]*) ;; *) killed=$value ;; esac
    fi
  done <"$counter"
fi
range "$output" "$most"; output_start=$start output_size=$size
newest Runner; runner=$file; range "$runner" "$most_log"; runner_start=$start runner_size=$size
newest Worker; worker=$file; range "$worker" "$most_log"; worker_start=$start worker_size=$size
echo "$output_start $output_size $killed $runner_start $runner_size $worker_start $worker_size"
echo "$used"
show "$output" "$output_start" "$output_size"
show "$runner" "$runner_start" "$runner_size"
show "$worker" "$worker_start" "$worker_size"
`

// killCounter returns the file in an instance in which the kernel counts processes
// that it killed for lack of memory. Instances that share a kernel have a counter of
// their own, since /proc/vmstat counts those of all of them.
func killCounter(t types.BackendType) string {
	switch t {
	case types.BackendIncusVM, types.BackendLXD, types.BackendFirecracker:
		return "/proc/vmstat"
	case types.BackendIncusContainer, types.BackendDocker, types.BackendOrbstack:
		return "/sys/fs/cgroup/memory.events"
	}
	return ""
}

// remains is what is left of a runner before its instance is deleted.
type remains struct {
	output  output
	killed  int64            // Processes that were killed for lack of memory
	diag    string           // The end of the runner's own logs
	stopped string           // Says how the container of the runner stopped, if it did
	used    jobusage.Numbers // What the job used, as the instance says
	usage   store.JobUsage   // The same with what the backend knows
}

// saveRemains stores the output of the Actions runner and what shows why it ended,
// before its instance is deleted. It takes a limited time and only logs errors, so
// that they do not prevent the deletion. The error only says that the output is missing.
func (m *Manager) saveRemains(ctx context.Context, r *store.Runner) error {
	if !hasOutput(r) {
		return nil
	}
	left, err := m.readRemains(ctx, r)
	if err == nil && left.output.end() > 0 {
		err = m.store.SaveRunnerOutput(r.ID, left.output.text, left.output.start)
	}
	if err != nil {
		m.log.Warn().Err(err).Str("runner", r.ID).Msg("Failed to save the runner's output")
	}
	if left.usage != (store.JobUsage{}) {
		if err := m.store.SetJobUsage(r.ID, left.usage); err != nil {
			m.log.Error().Err(err).Str("runner", r.ID).Msg("Failed to save what a job used")
		}
	}

	text := left.stopped
	if left.killed > 0 {
		text = m.killedText(r, left.killed)
	}
	m.addLogOnce(r.ID, logLevelInstance, text)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.endings[r.ID].lost { // Its job can have succeeded in the meantime
		m.addLogOnce(r.ID, logLevelDiag, left.diag)
	}
	return err
}

// addLogOnce stores a text in the logs of a runner, unless they have one of that
// level: the instance is read again if deleting it fails.
func (m *Manager) addLogOnce(id, level, text string) {
	if text == "" {
		return
	}
	if err := m.store.AddRunnerLogOnce(id, level, text); err != nil {
		m.log.Error().Err(err).Str("runner", id).Msg("Failed to store runner log")
	}
}

// killedText says how many processes were killed. The limit of the runner itself is
// not known, since the configuration can have changed.
func (m *Manager) killedText(r *store.Runner, killed int64) string {
	text := fmt.Sprintf("%d processes were killed for lack of memory.", killed)
	if killed == 1 {
		text = "1 process was killed for lack of memory."
	}
	if p := m.poolMgr.Get(r.PoolID); p != nil && p.Config.Instance.MemoryMB > 0 {
		text += fmt.Sprintf(" The pool's memory_mb is now %d.", p.Config.Instance.MemoryMB)
	}
	return text + "\n"
}

// readRemains reads what is left of a runner from its instance. If a container does
// not answer, it asks Docker whether it had stopped. Both share a time limit.
func (m *Manager) readRemains(ctx context.Context, r *store.Runner) (remains, error) {
	m.mu.Lock()
	end := m.endings[r.ID]
	m.mu.Unlock()
	// Deleting the runner forgets its JIT config
	secrets := m.secrets(r.ID)

	b, err := m.backends.Get(r.BackendType)
	if err != nil {
		return remains{}, err
	}
	cmd := []string{
		"sh", "-c", endScript, "end", runnerLogPath, strconv.Itoa(maxLogBytes), killCounter(b.Type()), strconv.Itoa(maxDiagBytes), jobusage.Path, jobusage.Kind(b.Type()),
	}
	if end.lost && r.Provider != config.ProviderGitea {
		cmd = append(cmd, runnerDirs...)
	}
	ctx, cancel := context.WithTimeout(ctx, m.logTimeout)
	defer cancel()
	left, err := bounded(ctx, m.logTimeout, func(ctx context.Context) (remains, error) {
		result, err := b.Exec(ctx, r.InstanceID.String, cmd, nil)
		if err == nil && result.ExitCode != 0 {
			// A job can have changed what the instance answers, so it is only a hint
			const most = 300
			text := cleanOutput(result.Stderr, secrets...)
			text = strings.ToValidUTF8(text[max(0, len(text)-most):], "")
			err = fmt.Errorf("exit code %d: %s", result.ExitCode, text)
		}
		if err == nil {
			return parseRemains(result.Stdout, secrets)
		}
		if !end.untouched || b.Type() != types.BackendDocker {
			return remains{}, err
		}
		instance, getErr := b.Get(ctx, r.InstanceID.String)
		if getErr != nil {
			return remains{}, errors.Join(err, getErr)
		}
		return remains{stopped: stoppedText(instance)}, err
	})
	if err == nil {
		left.usage = m.jobUsage(ctx, b, r, left.used)
	}
	return left, err
}

// stoppedText says how a container stopped, or nothing if it did not.
func stoppedText(i *types.Instance) string {
	if i.ExitCode == nil {
		return ""
	}
	text := fmt.Sprintf("The container stopped with exit code %d.\n", *i.ExitCode)
	if i.OutOfMemory {
		text += "Docker reports that it ran out of memory.\n"
	}
	return text
}

// parseRemains reads what endScript printed. A job controls the content of the files,
// so only the sizes in the first line say where each of them ends.
func parseRemains(stdout string, secrets []string) (remains, error) {
	errUnexpected := errors.New("unexpected answer from the instance")
	header, rest, _ := strings.Cut(stdout, "\n")
	used, rest, _ := strings.Cut(rest, "\n")
	fields := strings.Split(header, " ")
	var n [7]int64
	if len(fields) != len(n) {
		return remains{}, errUnexpected
	}
	for i, field := range fields {
		number, err := strconv.ParseInt(field, 10, 64)
		if err != nil || number < 0 || number > 1<<50 {
			if i != 2 {
				return remains{}, errUnexpected
			}
			number = 0 // Without the count of killed processes, the rest is still useful
		}
		n[i] = number
	}
	outputSize, runnerSize, workerSize := n[1], n[4], n[6]
	if outputSize > maxLogBytes || runnerSize > maxDiagBytes || workerSize > maxDiagBytes || outputSize+runnerSize+workerSize != int64(len(rest)) {
		return remains{}, errUnexpected
	}

	left := remains{output: newOutput(rest[:outputSize], n[0], 0, secrets), killed: n[2], used: jobusage.Parse(used)}
	rest = rest[outputSize:]
	for _, log := range []struct{ name, text string }{
		{"Runner_*.log", cleanDiag(rest[:runnerSize], n[3], secrets)},
		{"Worker_*.log", cleanDiag(rest[runnerSize:], n[5], secrets)},
	} {
		if strings.TrimSpace(log.text) != "" {
			left.diag = joinOutput(left.diag, "End of the newest "+log.name+":\n"+log.text)
		}
	}
	return left, nil
}

// cleanDiag returns the end of one of the runner's own logs, which begins at start. It
// is safe to store and to print. Since these logs have the message about the job, it
// also hides what looks like a secret.
func cleanDiag(text string, start int64, secrets []string) string {
	text = hide.Secrets(cleanOutput(text, secrets...))
	if start > 0 {
		text = dropPartialLine(text)
	}
	return text
}
