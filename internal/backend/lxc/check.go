package lxc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/cli"
)

// ErrUnreachable means that the client works, but cannot reach its server.
var ErrUnreachable = errors.New("the server cannot be reached")

// Check runs the version command of a client. That one also succeeds if the server
// cannot be reached, so Check then runs the info command to find out why.
func Check(ctx context.Context, version, info *exec.Cmd) error {
	for _, cmd := range []*exec.Cmd{version, info} {
		if cmd.Env == nil {
			cmd.Env = os.Environ()
		}
		cmd.Env = append(cmd.Env, "LC_ALL=C", "LANGUAGE=") // The output is translated
	}
	output, err := cli.CombinedOutput(ctx, version)
	if err != nil {
		return fmt.Errorf("%s CLI not available: %w", version.Args[0], err)
	}
	if !strings.Contains(string(output), "Server version: unreachable") {
		return nil
	}
	output, err = cli.CombinedOutput(ctx, info)
	if err == nil {
		return nil
	}
	reason := strings.TrimPrefix(strings.TrimSpace(string(output)), "Error: ")
	if reason == "" {
		reason = err.Error()
	}
	return fmt.Errorf("%w: %s", ErrUnreachable, reason)
}
