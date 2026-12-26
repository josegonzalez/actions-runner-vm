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
// not an error. Only the end of long output is returned. If the command was stopped with
// ctx or could not run, the result is not nil and has the output until then.
func Run(ctx context.Context, cmd *exec.Cmd, stdin io.Reader) (*types.ExecResult, error) {
	var stdout, stderr tailBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if stdin != nil {
		cmd.Stdin = stdin
	}

	err := run(ctx, cmd)
	result := &types.ExecResult{Stdout: string(stdout.Bytes()), Stderr: string(stderr.Bytes())}
	var exitErr *exec.ExitError
	switch {
	case errors.As(err, &exitErr):
		result.ExitCode = exitErr.ExitCode()
	case err != nil:
		result.ExitCode = -1
		return result, err
	}
	return result, nil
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

// Output runs cmd, which must have been created with ctx, and returns its standard
// output. If the command fails, the error is an exec.ExitError with the end of its
// standard error.
func Output(ctx context.Context, cmd *exec.Cmd) ([]byte, error) {
	var stdout bytes.Buffer
	var stderr tailBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := run(ctx, cmd)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		exitErr.Stderr = stderr.Bytes()
	}
	return stdout.Bytes(), err
}

// CombinedOutput runs cmd, which must have been created with ctx, and returns the
// end of its standard output and standard error, also if it fails.
func CombinedOutput(ctx context.Context, cmd *exec.Cmd) ([]byte, error) {
	var output tailBuffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	err := run(ctx, cmd)
	return output.Bytes(), err
}

// Start starts cmd, which must have been created with a context. Wait must be
// called afterwards.
func Start(cmd *exec.Cmd) error {
	cmd.WaitDelay = waitDelay
	return cmd.Start()
}

// Wait waits for a command that was started with Start and the same ctx.
func Wait(ctx context.Context, cmd *exec.Cmd) error {
	err := cmd.Wait()
	if errors.Is(err, exec.ErrWaitDelay) {
		// The command succeeded, but left a child behind
		return nil
	}
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func run(ctx context.Context, cmd *exec.Cmd) error {
	if err := Start(cmd); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	return Wait(ctx, cmd)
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
