package backendtest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/shell"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// maxHang is how long a call may take to return once it was stopped. That takes up
// to 5 seconds, and longer on a host with a high load.
const maxHang = 30 * time.Second

// StandIn puts scripts into the PATH in place of the commands with these names, and returns
// their directory, which they have as $dir. It ends the test if a command would still be
// another one, since the real one could delete an instance.
func StandIn(t *testing.T, scripts map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for name, script := range scripts {
		script = "#!/bin/sh\ndir=" + shell.Join(dir) + "\n" + script + "\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		if path, err := exec.LookPath(name); path != filepath.Join(dir, name) {
			t.Fatalf("Expected %s to be the one in %s, got %q: %v", name, dir, path, err)
		}
	}
	return dir
}

// CheckStops checks that calls of a backend return soon after their context ends,
// even if their command left a child behind that keeps its output open. It puts
// stand-ins for commands into the PATH that start such a child and do not end.
// Each call must run one of them.
func CheckStops(t *testing.T, commands []string, calls map[string]func(ctx context.Context) error) {
	t.Helper()
	children := t.TempDir()
	scripts := make(map[string]string, len(commands))
	for _, name := range commands {
		scripts[name] = fmt.Sprintf("sleep 120 &\ntouch %s/$!\nwait", shell.Join(children))
	}
	StandIn(t, scripts)
	started := func() []os.DirEntry {
		entries, err := os.ReadDir(children)
		if err != nil {
			t.Error(err)
		}
		return entries
	}
	t.Cleanup(func() {
		for _, child := range started() {
			if pid, err := strconv.Atoi(child.Name()); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		name string
		err  error
	}
	results := make(chan result, len(calls))
	left := make(map[string]bool)
	for name, call := range calls {
		left[name] = true
		go func() { results <- result{name, call(ctx)} }()
	}

	for deadline := time.Now().Add(maxHang); len(started()) < len(calls); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) || len(results) > 0 {
			t.Fatalf("Expected %d commands to hang, got %d", len(calls), len(started()))
		}
	}
	cancel()
	timeout := time.After(maxHang)
	for len(left) > 0 {
		select {
		case r := <-results:
			delete(left, r.name)
			if !errors.Is(r.err, context.Canceled) {
				t.Errorf("%s: expected the context's error, got %v", r.name, r.err)
			}
		case <-timeout:
			names := make([]string, 0, len(left))
			for name := range left {
				names = append(names, name)
			}
			t.Fatalf("Expected these calls to return: %s", strings.Join(names, ", "))
		}
	}
}

// CheckLimit checks that a call stops a command with an endless output at a limit. It puts
// a stand-in for the command into the PATH, which prints nothing unless its first argument
// is the given one.
func CheckLimit(t *testing.T, command, argument string, mebibytes int, call func(ctx context.Context) error) {
	t.Helper()
	StandIn(t, map[string]string{command: fmt.Sprintf("[ \"$1\" != '%s' ] || exec cat /dev/zero", argument)})
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	want := fmt.Sprintf("%s was stopped, since it printed more than %d MiB", command, mebibytes)
	if err := call(ctx); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%s %s: expected %q, got %v", command, argument, want, err)
	}
}

// CheckLongErrors checks that the errors of a backend have the end of a long output, which
// has the reason, and not all of it. It puts a stand-in for the command into the PATH.
func CheckLongErrors(t *testing.T, b types.Backend, command string) {
	t.Helper()
	StandIn(t, map[string]string{command: "{ head -c 100000 /dev/zero | tr '\\0' x; echo ' the reason'; } >&2\nexit 3"})
	_, create := b.Create(t.Context(), types.InstanceSpec{Name: "vm", Image: "image"})
	for name, err := range map[string]error{
		"Create": create,
		"Delete": b.Delete(t.Context(), "vm", true),
		"Start":  b.Start(t.Context(), "vm"),
		"Stop":   b.Stop(t.Context(), "vm", true),
	} {
		CheckLongError(t, name, 3, err)
	}
}

// CheckLongError checks the error of a command that ended with this exit code, after a long
// output with the reason at its end.
func CheckLongError(t *testing.T, name string, code int, err error) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: expected an error", name)
	} else if text := err.Error(); len(text) > 2500 || !strings.Contains(text, fmt.Sprintf("exit status %d, ", code)) || !strings.HasSuffix(text, "x the reason") {
		t.Errorf("%s: expected a short error with exit status %d and the reason, got %d bytes: %.100q", name, code, len(text), text)
	}
}
