package runner

import (
	"context"
	"fmt"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// GitHubClient is an interface for GitHub operations.
type GitHubClient interface {
	// RemoveUnlessBusy is as in provider.
	RemoveUnlessBusy(ctx context.Context, name string, id int64) (types.Removal, error)
	// RunnerExists reports whether GitHub still has a runner with this name.
	RunnerExists(ctx context.Context, name string) (bool, error)
	// RunnerConnection is as in connectionProvider.
	RunnerConnection(ctx context.Context, name string, id int64) (types.Connection, error)
}

// Providers has the clients of the providers that are configured. The others are
// nil.
type Providers struct {
	GitHub GitHubClient
	Gitea  GiteaClient
}

// provider is where runners are registered. Both the name and the ID identify a
// runner, since either can belong to another one there.
type provider interface {
	// RemoveUnlessBusy removes a runner that has no job. If the provider does not
	// refuse to remove one that has a job, it must find that out first. If the
	// runner's name has another ID there, it is unknown. It limits how long it
	// takes. With an error, the runner may have a job.
	RemoveUnlessBusy(ctx context.Context, name string, id int64) (types.Removal, error)
	// Deregister removes a runner that cannot run a job, because its instance is
	// gone or it was never started.
	Deregister(ctx context.Context, name string, id int64) (types.Removal, error)
	// RunnerExists reports whether the provider still has a runner, and whether it
	// is connected. A provider that forgets runners by itself always says that they
	// are.
	RunnerExists(ctx context.Context, name string, id int64) (exists, online bool, err error)
	// disables reports whether RemoveUnlessBusy first disables the runner, which
	// stays so after an error. It can take minutes then.
	disables() bool
}

// connectionProvider is a provider that arvm can ask whether a runner is connected,
// which costs a request of its own. Its runners only count as set up once they are.
// Those of other providers do when their start script has ended.
type connectionProvider interface {
	// RunnerConnection only says that a runner is offline if the provider says that
	// clearly, and that the runner has no job.
	RunnerConnection(ctx context.Context, name string, id int64) (types.Connection, error)
}

type gitHubProvider struct{ GitHubClient }

func (p gitHubProvider) Deregister(ctx context.Context, name string, id int64) (types.Removal, error) {
	return p.RemoveUnlessBusy(ctx, name, id)
}

func (p gitHubProvider) RunnerExists(ctx context.Context, name string, _ int64) (exists, online bool, err error) {
	exists, err = p.GitHubClient.RunnerExists(ctx, name)
	return exists, true, err
}

func (gitHubProvider) disables() bool { return false }

// provider returns a provider by its name, or nil if it is not configured.
func (m *Manager) provider(name string) provider {
	switch {
	case name == config.ProviderGitHub && m.ghClient != nil:
		return gitHubProvider{m.ghClient}
	case name == config.ProviderGitea && m.gitea != nil:
		return m.gitea
	}
	return nil
}

// These have the version, and the architecture in one of its places.
const (
	runnerURL      = "https://github.com/actions/runner/releases/download/v%s/actions-runner-linux-%s-%s.tar.gz"
	giteaRunnerURL = "https://dl.gitea.com/gitea-runner/%s/gitea-runner-%s-linux-%s"
)

// software is what runs the jobs of a provider in an instance.
type software struct {
	version string
	url     func(arch string) string // Where a build is. The install script knows it too
	archs   []string                 // That have a build, by their names in the URL
	dir     string                   // In the home of the user that runs the jobs
	// install is a script like installScript, with the same arguments
	install string
	// checked says that arvm gives the script the checksums. The other one gets them itself
	checked bool
	// start is a script like startScript. It reads the JIT config from its input
	start string
}

func (m *Manager) software(provider string) software {
	if provider == config.ProviderGitea {
		v := m.giteaRunnerVersion
		return software{
			version: v, dir: "gitea-runner", install: giteaInstallScript, start: giteaStartScript,
			url:   func(arch string) string { return fmt.Sprintf(giteaRunnerURL, v, v, arch) },
			archs: []string{"amd64", "arm64", "arm-7", "arm-6"},
		}
	}
	v := m.runnerVersion
	return software{
		version: v, dir: "actions-runner", install: installScript, checked: true, start: startScript,
		url:   func(arch string) string { return fmt.Sprintf(runnerURL, v, arch, v) },
		archs: []string{"x64", "arm64", "arm"},
	}
}
