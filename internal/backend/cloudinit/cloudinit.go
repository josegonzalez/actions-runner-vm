// Package cloudinit checks that cloud-init set up an instance as a pool's user
// data says, so that a runner missing its packages does not take jobs.
package cloudinit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// Vars, so that tests do not have to wait
var (
	// bootTimeout limits how long an instance may take to accept commands.
	bootTimeout = 5 * time.Minute
	// timeout limits how long cloud-init may take from then on. Installing
	// packages can take minutes.
	timeout = 15 * time.Minute
	// pollInterval is the time between attempts to run a command.
	pollInterval = time.Second
)

// ErrNotInstalled means that the instance's image does not contain cloud-init.
var ErrNotInstalled = errors.New("the image does not contain cloud-init, which instance.user_data needs")

// errNotApplied means that cloud-init was disabled or did not find the user data.
var errNotApplied = errors.New("cloud-init did not apply instance.user_data, the image's cloud-init is disabled or does not support how the backend passes it")

// Exec runs a command in an instance, like types.Backend's Exec.
type Exec func(ctx context.Context, id string, cmd []string, stdin io.Reader) (*types.ExecResult, error)

// statusScript waits for cloud-init to finish. It exits with 127 without
// cloud-init, as a shell does for a missing command. While it waits, cloud-init reads the
// errors before it looks whether the last stage has ended, so it can miss those of that
// stage. They are written before the stage ends, so a second look has all of them.
const statusScript = `command -v cloud-init >/dev/null || exit 127
output=$(cloud-init status --wait --long)
code=$?
case $code in 0 | 2) exec cloud-init status --long ;; esac
printf '%s\n' "$output"
exit $code`

// Wait waits for cloud-init to finish in an instance that accepts commands,
// and returns an error with its output if it failed.
func Wait(ctx context.Context, exec Exec, id string) error {
	_, err := wait(ctx, exec, id)
	return err
}

// WaitFromBoot is like Wait for an instance that may still be booting. It also
// returns an error if cloud-init finished without getting any user data, which
// cloud-init itself reports as a success.
func WaitFromBoot(ctx context.Context, exec Exec, id string) error {
	if err := waitForExec(ctx, exec, id); err != nil {
		return err
	}
	result, err := wait(ctx, exec, id)
	if err != nil {
		return err
	}
	if strings.Contains(result.Stdout, "status: disabled") {
		return errNotApplied
	}

	result, err = exec(ctx, id, []string{"test", "-s", "/var/lib/cloud/instance/user-data.txt"}, nil)
	if err != nil {
		return fmt.Errorf("failed to check cloud-init's user data: %w", err)
	}
	if result.ExitCode != 0 {
		return errNotApplied
	}
	return nil
}

// waitForExec waits until an instance accepts commands.
func waitForExec(ctx context.Context, exec Exec, id string) error {
	bootCtx, cancel := context.WithTimeout(ctx, bootTimeout)
	defer cancel()

	for {
		result, err := exec(bootCtx, id, []string{"true"}, nil)
		if err == nil && result.ExitCode == 0 {
			return nil
		}
		select {
		case <-bootCtx.Done():
			// It also ends with ctx, which is not a timeout
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return types.TimeLimit(errors.New("timeout waiting for instance to accept commands"))
		case <-time.After(pollInterval):
		}
	}
}

func wait(ctx context.Context, exec Exec, id string) (*types.ExecResult, error) {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	result, err := exec(waitCtx, id, []string{"sh", "-c", statusScript}, nil)
	if err != nil {
		if ctx.Err() == nil && waitCtx.Err() != nil {
			return nil, types.TimeLimit(fmt.Errorf("cloud-init did not finish within %s", timeout))
		}
		return nil, fmt.Errorf("failed to wait for cloud-init: %w", err)
	}

	switch result.ExitCode {
	case 0, 2:
		// 2 means it finished with recoverable errors, such as an unknown key
		return result, nil
	case 127:
		return nil, ErrNotInstalled
	}
	return nil, fmt.Errorf("cloud-init failed with exit code %d: %s%s", result.ExitCode, result.Stdout, result.Stderr)
}
