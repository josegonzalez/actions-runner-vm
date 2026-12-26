package runner

import (
	"slices"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// The scripts themselves need root and real users, see user_integration_test.go.

func withUserName(p config.PoolConfig, user string) config.PoolConfig {
	p.Instance.User = user
	return p
}

func TestUser_PreparedInBase(t *testing.T) {
	for user, want := range map[string]struct{ prepared, owner bool }{"runner": {true, true}, "ubuntu": {true, true}, config.RootUser: {}} {
		t.Run(user, func(t *testing.T) {
			bt := newBaseTest(t, baseOptions{pools: []config.PoolConfig{withUserName(withScript(nestedPool(), setupFile(t, testSetup)), user)}})
			first, second := bt.run("p1"), bt.run("p1")
			bt.wantState(first.ID, StateIdle, "")
			bt.wantState(second.ID, StateIdle, "")
			base := bt.base(0)
			build := strings.Replace(base, types.BasePrefix, types.BuildPrefix, 1)
			calls := []string{"docker install " + build}
			if want.prepared {
				calls = append(calls, "user "+build+" "+user+" nested")
			}
			calls = append(calls, "install "+build+" strict", "setup "+build+" "+testSetup)
			if want.owner {
				calls = append(calls, "owner "+build+" "+user+" actions-runner")
			}
			calls = append(calls, "seal "+build+" "+base, "register "+first.Name, "register "+second.Name)
			bt.want([]string{"docker install", "user", "install", "setup", "owner", "seal", "register"}, calls...)
		})
	}
}

func TestUser_FailsInBase(t *testing.T) {
	failure := func() (*types.ExecResult, error) { return &types.ExecResult{ExitCode: 1, Stderr: "the reason"}, nil }
	for name, tc := range map[string]struct {
		set  func(b *fakeCloner)
		want string
	}{
		"user":  {func(b *fakeCloner) { b.onUser = failure }, "user script failed with exit code 1: the reason"},
		"owner": {func(b *fakeCloner) { b.onOwner = failure }, "failed to prepare the user runner: owner script failed with exit code 1: the reason"},
	} {
		t.Run(name, func(t *testing.T) {
			bt := newBaseTest(t, baseOptions{})
			tc.set(bt.b)
			bt.wantState(bt.run("p1").ID, StateFailed, tc.want)
			bt.wantCount("seal", 0)
			bt.wantCount("register", 0)
			bt.wantCount("delete arvm.build.", 1)
		})
	}
}

// commandsOf returns the arguments of the scripts that a runner without cloning runs. The
// name of each script comes first.
func commandsOf(t *testing.T, user, provider string, nested bool, setup string, results map[string]*types.ExecResult) (*tracked, string, []string) {
	t.Helper()
	tt := newTracked(t)
	tt.b.results = results
	p := withUserName(tt.m.poolMgr.Get("test-pool").Config, user)
	p.Provider, p.Instance.Nested = provider, nested
	if setup != "" {
		p.Instance.SetupScript = setupFile(t, setup)
	}
	tt.m.runnerVersion, tt.m.giteaRunnerVersion = "9.9.9", "9.9.9"
	tt.m.poolMgr = pool.NewManager([]config.PoolConfig{p}, tt.s, tt.m.log)
	id := tt.start()
	tt.m.wg.Wait()
	names := map[string]string{
		dockerInstallScript: "docker", userScript: "user", installScript: "install", giteaInstallScript: "install",
		setupScript: "setup", ownerScript: "owner", startScript: "start", giteaStartScript: "start",
	}
	var commands []string
	for _, e := range tt.b.execs {
		args := []string{names[e.cmd[2]]}
		if len(e.cmd) > 4 {
			args = append(args, e.cmd[4:]...)
		}
		commands = append(commands, strings.Join(args, ","))
	}
	return tt, id, commands
}

func TestUser_WithoutCloning(t *testing.T) {
	for _, provider := range providers {
		dir := map[string]string{config.ProviderGitHub: "actions-runner", config.ProviderGitea: "gitea-runner"}[provider]
		for _, tc := range []struct {
			name, user string
			nested     bool
			setup      string
			want       []string
		}{
			// The same as before there was a choice
			{"root", config.RootUser, true, testSetup, []string{"docker", "install,9.9.9", "setup", "start,,,,container"}},
			{"runner", "runner", true, testSetup, []string{"docker,runner", "user,runner,nested", "install,9.9.9,,runner", "setup", "owner,runner," + dir, "start,,runner,,container"}},
			{"neither Docker nor a script", "ubuntu", false, "", []string{"user,ubuntu", "install,9.9.9,,ubuntu", "owner,ubuntu," + dir, "start,,ubuntu,,container"}},
		} {
			t.Run(provider+" "+tc.name, func(t *testing.T) {
				tt, id, commands := commandsOf(t, tc.user, provider, tc.nested, tc.setup, nil)
				if provider == config.ProviderGitHub {
					tt.want(id, StateIdle, true)
				}
				if !slices.Equal(commands, tc.want) {
					t.Errorf("Expected %q, got %q", tc.want, commands)
				}
			})
		}
	}
}

func TestUser_FailsWithoutCloning(t *testing.T) {
	for script, want := range map[string]string{
		userScript:  "failed to install runner: user script failed with exit code 1: the reason",
		ownerScript: "failed to prepare the user runner: owner script failed with exit code 1: the reason",
	} {
		tt, id, commands := commandsOf(t, "runner", config.ProviderGitHub, false, "", map[string]*types.ExecResult{script: {ExitCode: 1, Stdout: "output", Stderr: "the reason"}})
		tt.want(id, StateFailed, false)
		tt.wantMessage(id, want)
		if slices.ContainsFunc(commands, func(c string) bool { return strings.HasPrefix(c, "start") }) {
			t.Errorf("Expected no start, got %q", commands)
		}
	}
}

func TestUser_Hash(t *testing.T) {
	bt := newBaseTest(t, baseOptions{pools: []config.PoolConfig{
		withUserName(clonePool("root", "b1"), config.RootUser), withUserName(clonePool("runner", "b1"), "runner"), withUserName(clonePool("ubuntu", "b1"), "ubuntu"),
	}})
	root, runner, ubuntu := bt.hash("root"), bt.hash("runner"), bt.hash("ubuntu")
	if root == runner || root == ubuntu || runner == ubuntu {
		t.Errorf("Expected a base for each user, got %s, %s and %s", root, runner, ubuntu)
	}
}
