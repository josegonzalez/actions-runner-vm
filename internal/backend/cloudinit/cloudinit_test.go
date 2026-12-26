package cloudinit

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// fakeInstance stands in for an instance's commands.
type fakeInstance struct {
	bootAttempts int // Commands that fail before the instance accepts them
	status       types.ExecResult
	statusErr    error
	hang         bool // cloud-init never finishes
	noUserData   bool
}

func (f *fakeInstance) exec(ctx context.Context, _ string, cmd []string, _ io.Reader) (*types.ExecResult, error) {
	switch cmd[0] {
	case "true":
		if f.bootAttempts > 0 {
			f.bootAttempts--
			return &types.ExecResult{ExitCode: 1, Stderr: "agent isn't running"}, nil
		}
		return &types.ExecResult{}, nil
	case "test":
		if f.noUserData {
			return &types.ExecResult{ExitCode: 1}, nil
		}
		return &types.ExecResult{}, nil
	}
	if f.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &f.status, f.statusErr
}

func setLimits(t *testing.T, boot, finish time.Duration) {
	t.Helper()
	oldBoot, oldTimeout, oldInterval := bootTimeout, timeout, pollInterval
	bootTimeout, timeout, pollInterval = boot, finish, time.Millisecond
	t.Cleanup(func() { bootTimeout, timeout, pollInterval = oldBoot, oldTimeout, oldInterval })
}

func TestWait(t *testing.T) {
	cases := []struct {
		code int
		want string // Empty for no error
	}{
		{0, ""},
		{1, "cloud-init failed with exit code 1: status: error"},
		{2, ""},
		{127, ErrNotInstalled.Error()},
	}
	for _, c := range cases {
		f := &fakeInstance{status: types.ExecResult{ExitCode: c.code, Stdout: "status: error"}}
		checkError(t, Wait(t.Context(), f.exec, "i"), c.want)
	}

	f := &fakeInstance{statusErr: errors.New("connection lost")}
	checkError(t, Wait(t.Context(), f.exec, "i"), "failed to wait for cloud-init: connection lost")
}

func TestWaitFromBoot(t *testing.T) {
	setLimits(t, 50*time.Millisecond, 50*time.Millisecond)
	cases := []struct {
		name     string
		instance fakeInstance
		want     string // Empty for no error
	}{
		{"applied", fakeInstance{status: types.ExecResult{Stdout: "status: done"}}, ""},
		{"still booting", fakeInstance{bootAttempts: 3}, ""},
		{"never boots", fakeInstance{bootAttempts: 1 << 30}, "timeout waiting for instance to accept commands"},
		{"failed", fakeInstance{status: types.ExecResult{ExitCode: 1}}, "exit code 1"},
		{"not installed", fakeInstance{status: types.ExecResult{ExitCode: 127}}, ErrNotInstalled.Error()},
		{"disabled", fakeInstance{status: types.ExecResult{Stdout: "status: disabled\n"}}, errNotApplied.Error()},
		{"no user data", fakeInstance{status: types.ExecResult{Stdout: "status: done"}, noUserData: true}, errNotApplied.Error()},
		{"too slow", fakeInstance{hang: true}, "cloud-init did not finish within 50ms"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := WaitFromBoot(t.Context(), c.instance.exec, "i")
			checkError(t, err, c.want)
			if want := c.name == "never boots" || c.name == "too slow"; errors.Is(err, types.ErrTimeLimit) != want {
				t.Errorf("Expected time limit=%v, got %v", want, err)
			}
		})
	}
}

func TestWaitFromBootCanceled(t *testing.T) {
	setLimits(t, time.Minute, time.Minute)
	for name, f := range map[string]*fakeInstance{
		"booting": {bootAttempts: 1 << 30},
		"running": {hang: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer cancel()
			start := time.Now()
			if err := WaitFromBoot(ctx, f.exec, "i"); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Expected the context's error, got %v", err)
			}
			if elapsed := time.Since(start); elapsed > 10*time.Second {
				t.Errorf("Expected to stop with the context, took %s", elapsed)
			}
		})
	}
}

func TestStatusScript(t *testing.T) {
	const wait, status = "status --wait --long", "status --long"
	for _, tt := range []struct {
		name     string
		script   string // Of cloud-init, or empty if there is none. $w is set while it waits
		want     string
		wantCode int
	}{
		{"not installed", "", "", 127},
		{"done", `echo "$@"`, status, 0},
		{"recoverable errors", `echo "$@"; exit 2`, status, 2},
		{"failed", `echo "$@"; exit 1`, wait, 1},
		{"stopped", `echo "$@"; exit 143`, wait, 143},
		{"failed, but the first answer is too early", `[ "$w" ] && echo done && exit; echo "$@"; exit 1`, status, 1},
		{"failed, but the first answer only has recoverable errors", `[ "$w" ] && echo done && exit 2; echo "$@"; exit 1`, status, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bin := t.TempDir()
			if tt.script != "" {
				script := "#!/bin/sh\ncase \"$*\" in *--wait*) w=1 ;; *) w= ;; esac\n" + tt.script + "\n"
				if err := os.WriteFile(filepath.Join(bin, "cloud-init"), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("/bin/sh", "-c", statusScript)
			cmd.Env = []string{"PATH=" + bin}
			output, _ := cmd.Output()
			if got, code := strings.TrimSpace(string(output)), cmd.ProcessState.ExitCode(); got != tt.want || code != tt.wantCode {
				t.Errorf("Expected %q and exit code %d, got %q and %d", tt.want, tt.wantCode, got, code)
			}
		})
	}
}

func checkError(t *testing.T, err error, want string) {
	t.Helper()
	if want == "" {
		if err != nil {
			t.Errorf("Unexpected error: %v", err)
		}
		return
	}
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Expected an error with %q, got %v", want, err)
	}
}
