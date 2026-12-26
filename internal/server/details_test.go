package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// The setting reaches the instance, without anything that names its host.
func TestJobLogDetailsAreWired(t *testing.T) {
	valid := newTestServer(t, "")
	valid.shutdown()
	for _, details := range []bool{false, true} {
		dir := t.TempDir()
		calls := filepath.Join(dir, "calls")
		// Stands in for the docker command, and writes the last argument of each call
		script := `#!/bin/sh
for arg; do
  if [ "$arg" = inspect ]; then echo '[{"Name":"/x","State":{"Status":"running"}}]'; exit 0; fi
done
printf '%s\n' "$@" >>'` + calls + `'
`
		if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

		cfg := *valid.cfg
		cfg.Database.Path = filepath.Join(dir, "test.db")
		cfg.Global.JobLogDetails = details
		cfg.Backends = []config.BackendConfig{{Name: "pi1", Type: "docker", Remote: "ssh://pi1.example.com"}}
		cfg.Pools = []config.PoolConfig{{Name: "p1", Provider: config.ProviderGitHub, Backend: "pi1", MaxRunners: 1, Ephemeral: true,
			Instance: config.InstanceConfig{Image: "pi1.example.com:5000/team/image:1", User: config.RootUser}}}
		srv, err := New(&cfg, valid.log)
		if err != nil {
			t.Fatal(err)
		}
		m := srv.runnerMgr.(*runner.Manager)
		if err := m.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		id, err := m.CreateRunner(context.Background(), "p1", func(context.Context, string) (*types.JITConfig, error) {
			return &types.JITConfig{RunnerID: 1, Encoded: "secret"}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		// It waits for GitHub then. Stopping waits until the start script has ended
		for deadline := time.Now().Add(10 * time.Second); m.Get(id).State != runner.StateRegistering; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("Expected the runner to start, got %+v", m.Get(id))
			}
		}
		srv.shutdown()

		output, err := os.ReadFile(calls)
		if err != nil {
			t.Fatal(err)
		}
		got := strings.Split(strings.TrimSpace(string(output)), "\n")
		info := got[max(0, len(got)-4)] // Before the user, the actions and the kind of the instance
		if want := `[{"detail":"Pool: p1\nImage: team/image:1","group":"arvm"}]`; (info == want) != details {
			t.Errorf("Expected details: %v, got the argument %q", details, info)
		}
		if !details && strings.Contains(string(output), "Pool: ") {
			t.Errorf("Expected no details, got %s", output)
		}
	}
}
