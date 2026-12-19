// Package cli runs the command-line tools that backends use.
package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

const (
	// MaxOutput limits how much of each output stream is kept. Jobs control
	// what runs in an instance, so its output can have any size.
	MaxOutput = 1 << 20
	// waitDelay is how long to wait for the output to end once the command has
	// exited or was canceled. A child that keeps it open would block forever.
	waitDelay = 5 * time.Second
)

// Run runs cmd, which must have been created with ctx. A non-zero exit code is
// not an error. Only the end of long output is returned.
func Run(ctx context.Context, cmd *exec.Cmd, stdin io.Reader) (*types.ExecResult, error) {
	var stdout, stderr tailBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if stdin != nil {
		cmd.Stdin = stdin
	}

	exitCode := 0
	if err := run(ctx, cmd); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return nil, err
		}
		exitCode = exitErr.ExitCode()
	}
	return &types.ExecResult{
		Stdout:   string(stdout.Bytes()),
		Stderr:   string(stderr.Bytes()),
		ExitCode: exitCode,
	}, nil
}

// Logs runs cmd, which must have been created with ctx and print logs, and
// returns the end of its combined output.
func Logs(ctx context.Context, cmd *exec.Cmd) (io.ReadCloser, error) {
	var output tailBuffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := run(ctx, cmd); err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(output.Bytes())), nil
}

func run(ctx context.Context, cmd *exec.Cmd) error {
	cmd.WaitDelay = waitDelay
	err := cmd.Run()
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		// The command succeeded, but left a child behind
		return nil
	}
	return err
}

// tailBuffer keeps the last MaxOutput bytes written to it.
type tailBuffer struct {
	data []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.data = append(b.data, p...)
	if len(b.data) > 2*MaxOutput {
		b.data = b.data[:copy(b.data, b.Bytes())]
	}
	return len(p), nil
}

// Bytes returns what is kept of the output.
func (b *tailBuffer) Bytes() []byte {
	return b.data[max(0, len(b.data)-MaxOutput):]
}
