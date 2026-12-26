package runner

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// Where the job hooks of a pool are in an instance. The runner chooses the shell by the
// ending.
const (
	startedHookPath   = "/opt/arvm/job-started.sh"
	completedHookPath = "/opt/arvm/job-completed.sh"
)

// hookScript writes the job hook that it reads from stdin to the path that is its first
// argument. It never writes through a link that an image has there.
const hookScript = `#!/bin/bash
set -e
DIR="$(dirname "$1")"
mkdir -p "$DIR"
chmod 0755 "$DIR"
rm -f "$1"
cat >"$1"
chmod 0755 "$1"
`

// jobHook is a script that the runner runs before or after a job.
type jobHook struct {
	setting, file  string
	variable, path string // In the instance
}

// jobHooks returns the hooks that a pool has.
func jobHooks(cfg config.InstanceConfig) []jobHook {
	return slices.DeleteFunc([]jobHook{
		{"job_started_hook", cfg.JobStartedHook, "ACTIONS_RUNNER_HOOK_JOB_STARTED", startedHookPath},
		{"job_completed_hook", cfg.JobCompletedHook, "ACTIONS_RUNNER_HOOK_JOB_COMPLETED", completedHookPath},
	}, func(h jobHook) bool { return h.file == "" })
}

// ReadJobHook returns the contents of a job hook. The runner needs no line with an
// interpreter, since it always uses bash.
func ReadJobHook(path string) ([]byte, error) {
	script, err := readScript(path)
	if err != nil {
		return nil, err
	}
	if line, _, _ := bytes.Cut(script, []byte("\n")); bytes.HasSuffix(line, []byte("\r")) {
		return nil, fmt.Errorf("%s has Windows line endings (CRLF), which bash does not understand. Save it with Unix line endings (LF)", path)
	}
	return script, nil
}

// copyJobHooks copies the hooks of a pool into an instance.
func (m *Manager) copyJobHooks(ctx context.Context, b types.Backend, instanceID string, cfg config.InstanceConfig) error {
	for _, h := range jobHooks(cfg) {
		script, err := ReadJobHook(h.file)
		if err != nil {
			return fmt.Errorf("failed to read %s: %w", h.setting, err)
		}
		result, err := b.Exec(ctx, instanceID, []string{"bash", "-c", hookScript, "hook", h.path}, bytes.NewReader(script))
		if err != nil {
			return fmt.Errorf("failed to copy %s: %w", h.setting, err)
		}
		if result.ExitCode != 0 {
			return fmt.Errorf("failed to copy %s: exit code %d: %s", h.setting, result.ExitCode, result.Stderr)
		}
	}
	return nil
}

// jobVariables returns lines with the variables that the jobs of a pool get. Config makes
// sure that a name or value cannot be more than a part of its line.
func jobVariables(cfg config.InstanceConfig) string {
	var lines strings.Builder
	for _, name := range slices.Sorted(maps.Keys(cfg.Env)) {
		fmt.Fprintf(&lines, "%s=%s\n", name, cfg.Env[name])
	}
	for _, h := range jobHooks(cfg) {
		fmt.Fprintf(&lines, "%s=%s\n", h.variable, h.path)
	}
	return lines.String()
}

// setsToolCache reports whether a pool chooses the tool cache with a variable.
func setsToolCache(cfg config.InstanceConfig) bool {
	for _, name := range []string{"RUNNER_TOOL_CACHE", "RUNNER_TOOLSDIRECTORY", "AGENT_TOOLSDIRECTORY"} {
		if _, ok := cfg.Env[name]; ok {
			return true
		}
	}
	return false
}

// startInput returns what a start script reads: the JIT config, and after an empty line
// the lines of jobVariables.
func startInput(jitConfig, variables string) io.Reader {
	input := strings.TrimSuffix(jitConfig, "\n") + "\n"
	if variables != "" {
		input += "\n" + variables
	}
	return strings.NewReader(input)
}
