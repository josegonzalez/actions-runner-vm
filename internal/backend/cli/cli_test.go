package cli

import (
	"context"
	"errors"
	"io"
	"os/exec"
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
