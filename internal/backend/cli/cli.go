// Package cli runs the command-line tools that backends use.
package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"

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

// Limit is the most bytes that a command may print whose output callers parse, so that it
// is not cut. Several such commands can run at once, so each gets no more than it needs.
type Limit int

const (
	// ShortAnswer is for a few lines, such as a version.
	ShortAnswer Limit = 1 << 20
	// InstanceAnswer is for an instance with all its settings, which can have its user data.
	InstanceAnswer Limit = 16 << 20
	// ListAnswer is for a few thousand instances.
	ListAnswer Limit = 64 << 20
)

// Run runs cmd, which must have been created with ctx. A non-zero exit code is
// not an error. Only the end of long output is returned. If the command was stopped with
// ctx or could not run, the result is not nil and has the output until then.
func Run(ctx context.Context, cmd *exec.Cmd, stdin io.Reader) (*types.ExecResult, error) {
	var stdout, stderr TailBuffer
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
	var output TailBuffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := run(ctx, cmd); err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(output.Bytes())), nil
}

// Output runs cmd, which must have been created with ctx, and returns its standard
// output. If the command fails, the error is an exec.ExitError with the end of its
// standard error. A command that prints more than limit is stopped.
func Output(ctx context.Context, cmd *exec.Cmd, limit Limit) ([]byte, error) {
	stdout := answerBuffer{cmd: cmd, limit: limit}
	err := stdout.run(ctx)
	return stdout.data.Bytes(), err
}

// Discard is like Output for a command whose standard output is not needed. It keeps none
// of it in memory.
func Discard(ctx context.Context, cmd *exec.Cmd, limit Limit) error {
	stdout := answerBuffer{cmd: cmd, limit: limit, discard: true}
	return stdout.run(ctx)
}

// run runs the command, and leaves nothing in the buffer if it printed too much.
func (b *answerBuffer) run(ctx context.Context) error {
	var stderr TailBuffer
	b.cmd.Stdout = b
	b.cmd.Stderr = &stderr
	err := run(ctx, b.cmd)
	if b.exceeded {
		b.data.Reset()
		// Not the error of the command, which says that it was killed
		return fmt.Errorf("%s was stopped, since it printed more than %d MiB", filepath.Base(b.cmd.Path), b.limit>>20)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		exitErr.Stderr = stderr.Bytes()
	}
	return err
}

// WithStderr adds the end of what a command printed to stderr to the error of Output or
// Discard.
func WithStderr(err error) error {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return fmt.Errorf("%w: %s", err, Printable(exitErr.Stderr))
	}
	return err
}

// Printable returns the end of an output for an error, without characters that could control
// a terminal, since it can come from a server.
func Printable(output []byte) string {
	const limit = 2 << 10
	output = output[max(0, len(output)-limit):]
	text := strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)) {
			return '?'
		}
		return r
	}, strings.ToValidUTF8(string(output), "?"))
	return strings.TrimSpace(text)
}

// CombinedOutput runs cmd, which must have been created with ctx, and returns the
// end of its standard output and standard error, also if it fails.
func CombinedOutput(ctx context.Context, cmd *exec.Cmd) ([]byte, error) {
	var output TailBuffer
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

// answerBuffer keeps up to limit bytes, unless it discards them, and stops cmd if it prints
// more.
type answerBuffer struct {
	cmd      *exec.Cmd
	limit    Limit
	discard  bool
	size     int
	data     bytes.Buffer
	exceeded bool
}

func (b *answerBuffer) Write(p []byte) (int, error) {
	b.size += len(p)
	if b.size > int(b.limit) {
		b.exceeded = true
		// The error only closes the pipe, which a command can ignore
		_ = b.cmd.Process.Kill()
		return 0, errors.New("too much output")
	}
	if b.discard {
		return len(p), nil
	}
	return b.data.Write(p)
}

// TailBuffer keeps the last MaxOutput bytes written to it.
type TailBuffer struct {
	data []byte
}

func (b *TailBuffer) Write(p []byte) (int, error) {
	b.data = append(b.data, p...)
	if len(b.data) > 2*MaxOutput {
		b.data = b.data[:copy(b.data, b.Bytes())]
	}
	return len(p), nil
}

// Bytes returns what is kept of the output.
func (b *TailBuffer) Bytes() []byte {
	return b.data[max(0, len(b.data)-MaxOutput):]
}
