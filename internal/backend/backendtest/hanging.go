package backendtest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// maxHang is how long a call may take to return once it was stopped. That takes up
// to 5 seconds, and longer on a host with a high load.
const maxHang = 30 * time.Second

// CheckStops checks that calls of a backend return soon after their context ends,
// even if their command left a child behind that keeps its output open. It puts
// stand-ins for commands into the PATH that start such a child and do not end.
// Each call must run one of them.
func CheckStops(t *testing.T, commands []string, calls map[string]func(ctx context.Context) error) {
	t.Helper()
	bin, children := t.TempDir(), t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\nsleep 120 &\ntouch '%s'/$!\nwait\n", children)
	for _, name := range commands {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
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
	bin := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\n[ \"$1\" != '%s' ] || exec cat /dev/zero\n", argument)
	if err := os.WriteFile(filepath.Join(bin, command), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	want := fmt.Sprintf("%s was stopped, since it printed more than %d MiB", command, mebibytes)
	if err := call(ctx); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%s %s: expected %q, got %v", command, argument, want, err)
	}
}
