package runner

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// startNested creates a runner of a pool with or without nested. It returns its ID,
// and the requests for Docker and the registration in their order.
func (tt *tracked) startNested(nested bool, provider string) (id string, calls []string) {
	tt.Helper()
	p := tt.m.poolMgr.Get("test-pool").Config
	p.Instance.Nested, p.Provider = nested, provider
	tt.m.poolMgr = pool.NewManager([]config.PoolConfig{p}, tt.s, tt.m.log)
	tt.m.bases.limits.poll = time.Millisecond
	id, err := tt.m.CreateRunner(context.Background(), "test-pool", func(ctx context.Context, name string) (*types.JITConfig, error) {
		tt.b.calls.add("register")
		return fakeJIT(ctx, name)
	})
	if err != nil {
		tt.Fatal(err)
	}
	tt.m.wg.Wait()
	calls = slices.DeleteFunc(tt.b.calls.get(), func(c string) bool { return c != "docker info" && c != "register" })
	return id, calls
}

func TestNested_WaitsForDocker(t *testing.T) {
	for _, provider := range []string{config.ProviderGitHub, config.ProviderGitea} {
		t.Run(provider, func(t *testing.T) {
			tt := newTracked(t)
			tt.b.typ = types.BackendFirecracker
			tt.b.onDocker = func() (*types.ExecResult, error) {
				if tt.b.calls.count("docker info") < 3 {
					return &types.ExecResult{ExitCode: 1, Stderr: "cannot connect"}, nil
				}
				return &types.ExecResult{}, nil
			}
			id, calls := tt.startNested(true, provider)
			tt.want(id, StateIdle, true)
			if want := []string{"docker info", "docker info", "docker info", "register"}; !slices.Equal(calls, want) {
				t.Errorf("Expected %v, got %v", want, calls)
			}
		})
	}
}

func TestNested_DockerDoesNotStart(t *testing.T) {
	testConnection(t, func(t *testing.T, tt *connectionTest) {
		tt.b.typ = types.BackendFirecracker
		if limit := tt.m.bases.limits.docker; limit != 2*time.Minute {
			t.Errorf("Expected a limit of 2 minutes, got %s", limit)
		}
		tt.m.bases.limits.docker = 50 * time.Millisecond
		tt.b.onDocker = func() (*types.ExecResult, error) {
			return &types.ExecResult{ExitCode: 1, Stderr: "cannot connect"}, nil
		}
		start := time.Now()
		id, calls := tt.startNested(true, config.ProviderGitHub)
		wantTook(t, start, 50*time.Millisecond)
		tt.want(id, StateFailed, false)
		tt.wantMessage(id, "docker did not start within 50ms: exit code 1: cannot connect")
		tt.wantFailures(1)
		if slices.Contains(calls, "register") {
			t.Error("Expected the runner not to be registered")
		}
	})
}

// The limit for the whole installation also applies to the wait.
func TestNested_InstallLimit(t *testing.T) {
	tt := newTracked(t)
	tt.b.typ = types.BackendFirecracker
	tt.m.limits.install = 50 * time.Millisecond
	tt.b.onDocker = func() (*types.ExecResult, error) { return &types.ExecResult{ExitCode: 1}, nil }
	id, _ := tt.startNested(true, config.ProviderGitHub)
	tt.wantMessage(id, "took longer than 50ms")
}

// The limit for Docker ends at the same time as that of the caller, or just before
// it is noticed. The error must have the limit of the caller.
func TestWaitForDocker_CallerEnds(t *testing.T) {
	tt := newTracked(t)
	ctx, cancel := context.WithCancel(context.Background())
	tt.b.onDocker = func() (*types.ExecResult, error) {
		time.Sleep(2 * time.Millisecond) // Both contexts have ended after this
		cancel()
		return &types.ExecResult{ExitCode: 1}, nil
	}
	tt.m.bases.limits.docker = time.Millisecond
	b, err := tt.m.backends.Get("test-backend")
	if err != nil {
		t.Fatal(err)
	}
	for range 50 { // The order in which they are noticed is random
		if err := tt.m.bases.waitForDocker(ctx, b, "i"); err != context.Canceled {
			t.Fatalf("Expected the caller's error, got %v", err)
		}
	}
}

// With this mark, the message can name the limits of the speed.
func TestWaitForDocker_MarksTimeLimit(t *testing.T) {
	tt := newTracked(t)
	tt.b.onDocker = func() (*types.ExecResult, error) { return &types.ExecResult{ExitCode: 1}, nil }
	tt.m.bases.limits.docker = time.Millisecond
	b, err := tt.m.backends.Get("test-backend")
	if err != nil {
		t.Fatal(err)
	}
	if err := tt.m.bases.waitForDocker(t.Context(), b, "i"); !errors.Is(err, types.ErrTimeLimit) {
		t.Errorf("Expected an error about the time limit, got %v", err)
	}
}

func TestNested_DoesNotWait(t *testing.T) {
	for _, tc := range []struct {
		name    string
		nested  bool
		backend types.BackendType
	}{
		{"backend has waited", true, types.BackendDocker},
		{"not nested", false, types.BackendFirecracker},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tt := newTracked(t)
			tt.b.typ = tc.backend
			id, calls := tt.startNested(tc.nested, config.ProviderGitHub)
			tt.want(id, StateIdle, true)
			if want := []string{"register"}; !slices.Equal(calls, want) {
				t.Errorf("Expected %v, got %v", want, calls)
			}
		})
	}
}
