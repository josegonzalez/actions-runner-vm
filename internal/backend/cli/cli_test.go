package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

func sh(ctx context.Context, script string) *exec.Cmd {
	return exec.CommandContext(ctx, "sh", "-c", script)
}

func TestRun(t *testing.T) {
	ctx := context.Background()
	result, err := Run(ctx, sh(ctx, "cat; echo oops >&2; exit 3"), strings.NewReader("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if result.Stdout != "hello" || result.Stderr != "oops\n" || result.ExitCode != 3 {
		t.Errorf("Unexpected result: %+v", result)
	}

	if _, err := Run(ctx, exec.CommandContext(ctx, "/nonexistent/command"), nil); err == nil {
		t.Error("Expected an error for a missing command")
	}
}

func TestRunKeepsTheOutputOfAStoppedCommand(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result, err := Run(ctx, sh(ctx, "echo one; echo two; echo oops >&2; exec sleep 30"), nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Expected the context's error, got %v", err)
	}
	if result == nil || result.Stdout != "one\ntwo\n" || result.Stderr != "oops\n" || result.ExitCode != -1 {
		t.Errorf("Expected the output until then, got %+v", result)
	}
}

func TestRunKeepsTheEndOfLongOutput(t *testing.T) {
	ctx := context.Background()
	script := "head -c 5000000 /dev/zero; printf end"
	result, err := Run(ctx, sh(ctx, script), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Stdout) != MaxOutput || !strings.HasSuffix(result.Stdout, "\x00end") {
		t.Errorf("Expected the last %d bytes, got %d", MaxOutput, len(result.Stdout))
	}

	logs, err := Logs(ctx, sh(ctx, script+"; printf ' err' >&2"))
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(logs)
	if len(data) != MaxOutput || !strings.HasSuffix(string(data), "end err") {
		t.Errorf("Expected the last %d bytes, got %d", MaxOutput, len(data))
	}
}

func TestRunCanceledWhileChildKeepsOutputOpen(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := Run(ctx, sh(ctx, "sleep 30 & wait"), nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Expected the context's error, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 20*time.Second {
		t.Errorf("Expected Run to give up on the child, took %s", elapsed)
	}
}

func TestLogsError(t *testing.T) {
	ctx := context.Background()
	if _, err := Logs(ctx, sh(ctx, "exit 1")); err == nil {
		t.Error("Expected an error")
	}
}

// A command that succeeded counts as successful, even if it left a child behind
// that keeps its output open, and if its context ends meanwhile.
func TestSuccessWithChildLeft(t *testing.T) {
	const script = "sleep 60 & echo ok"
	for name, call := range map[string]func(ctx context.Context) (string, error){
		"Output": func(ctx context.Context) (string, error) {
			output, err := Output(ctx, sh(ctx, script), ShortAnswer)
			return string(output), err
		},
		"CombinedOutput": func(ctx context.Context) (string, error) {
			output, err := CombinedOutput(ctx, sh(ctx, script))
			return string(output), err
		},
		"Run": func(ctx context.Context) (string, error) {
			result, err := Run(ctx, sh(ctx, script), nil)
			if err != nil {
				return "", err
			}
			return result.Stdout, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Ends after the command, but before arvm stops to wait for the child
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			start := time.Now()
			output, err := call(ctx)
			if output != "ok\n" || err != nil {
				t.Errorf("Expected ok, got %q, %v", output, err)
			}
			if elapsed := time.Since(start); elapsed > 30*time.Second {
				t.Errorf("Expected the call not to wait for the child, took %s", elapsed)
			}
		})
	}
}

func TestOutput(t *testing.T) {
	ctx := context.Background()
	// Unlike other output, it is not cut, since callers parse it. The limit itself is allowed
	for _, limit := range []Limit{ShortAnswer, InstanceAnswer, ListAnswer} {
		output, err := Output(ctx, sh(ctx, "echo ignored >&2; head -c "+strconv.Itoa(int(limit))+" /dev/zero"), limit)
		if err != nil || len(output) != int(limit) {
			t.Errorf("Expected all %d bytes, got %d, %v", limit, len(output), err)
		}
		_, err = Output(ctx, sh(ctx, "head -c "+strconv.Itoa(int(limit)+1)+" /dev/zero"), limit)
		if want := fmt.Sprintf("sh was stopped, since it printed more than %d MiB", limit/(1<<20)); err == nil || err.Error() != want {
			t.Errorf("Expected %q, got %v", want, err)
		}
	}

	output, err := Output(ctx, sh(ctx, "echo out; echo oops >&2; exit 3"), ShortAnswer)
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 || string(exitErr.Stderr) != "oops\n" || string(output) != "out\n" {
		t.Errorf("Expected exit code 3 with its output, got %q, %v", output, err)
	}
	output, err = CombinedOutput(ctx, sh(ctx, "echo out; echo oops >&2; exit 3"))
	if !errors.As(err, &exitErr) || string(output) != "out\noops\n" {
		t.Errorf("Expected exit code 3 with its output, got %q, %v", output, err)
	}
}

// Without the output, everything else is the same.
func TestDiscard(t *testing.T) {
	ctx := t.Context()
	if err := Discard(ctx, sh(ctx, "head -c "+strconv.Itoa(int(ShortAnswer))+" /dev/zero"), ShortAnswer); err != nil {
		t.Errorf("Expected the limit itself to be allowed, got %v", err)
	}
	err := Discard(ctx, sh(ctx, "head -c "+strconv.Itoa(int(ShortAnswer)+1)+" /dev/zero"), ShortAnswer)
	if err == nil || err.Error() != "sh was stopped, since it printed more than 1 MiB" {
		t.Errorf("Expected the limit, got %v", err)
	}
	var exitErr *exec.ExitError
	if err := Discard(ctx, sh(ctx, "echo out; echo oops >&2; exit 3"), ShortAnswer); !errors.As(err, &exitErr) || string(exitErr.Stderr) != "oops\n" {
		t.Errorf("Expected the exit code with stderr, got %v", err)
	}
	buffer := answerBuffer{limit: ShortAnswer, discard: true}
	if n, err := buffer.Write([]byte("text")); err != nil || n != 4 || buffer.data.Len() != 0 {
		t.Errorf("Expected to keep nothing, got %d bytes, %v", buffer.data.Len(), err)
	}
}

// A broken server can make a command print without end.
func TestOutput_TooLarge(t *testing.T) {
	for name, script := range map[string]string{
		"without end":     "exec cat /dev/zero",
		"one byte more":   "head -c " + strconv.Itoa(int(ShortAnswer)+1) + " /dev/zero",
		"failed":          "head -c " + strconv.Itoa(int(ShortAnswer)+1) + " /dev/zero; echo secret >&2; exit 3",
		"does not notice": "trap '' PIPE; cat /dev/zero 2>/dev/null; exec sleep 60",
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			start := time.Now()
			output, err := Output(ctx, sh(ctx, script), ShortAnswer)
			if err == nil || err.Error() != "sh was stopped, since it printed more than 1 MiB" || len(output) != 0 {
				t.Errorf("Expected the command and the limit, got %d bytes, %v", len(output), err)
			}
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				t.Error("Expected no exit code, since arvm stopped the command")
			}
			if elapsed := time.Since(start); elapsed > 30*time.Second {
				t.Errorf("Expected the command to be stopped, took %s", elapsed)
			}
		})
	}
}
