package doctor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/josegonzalez/actions-runner-vm/internal/gitea"
	"github.com/josegonzalez/actions-runner-vm/internal/hide"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
)

const (
	slowGitea = "Check the network, gitea.url and the proxy settings of this user"
	saveToken = "Save the token in a file and set gitea.token_path to the path of that file"
)

func (d *doctor) giteaChecks() []check {
	if !d.cfg.Gitea.Configured() {
		return nil
	}
	return []check{{name: "Gitea", slow: slowGitea, run: func(ctx context.Context) []Result { return []Result{d.gitea(ctx)} }}}
}

// gitea checks the token, and that it gives access to the runners of the scope.
func (d *doctor) gitea(ctx context.Context) Result {
	cfg := d.cfg.Gitea
	client, err := gitea.NewClient(cfg, metrics.New())
	path := cfg.TokenPath
	switch {
	case err == nil:
	case cfg.Token == "" && !d.isFile(path):
		return problem(hide.NoFile("gitea.token_path"), saveToken)
	case errors.Is(err, fs.ErrNotExist):
		return problem("the file of gitea.token_path does not exist: "+path,
			cmp.Or(credentialFix(err), "Correct gitea.token_path. A relative path starts at the directory that arvm is started in"))
	case errors.Is(err, fs.ErrPermission):
		return d.unreadable("gitea.token_path", path, err)
	default:
		return problem(err.Error(), "Correct the gitea section of the configuration, or the file that gitea.token_path names")
	}

	if err := client.CheckAccess(ctx); err != nil {
		return problem(err.Error(), "Check gitea.url, gitea.scope and the network, and whether the token is valid and its user may manage the runners of the scope")
	}
	scope := cfg.Scope.Type
	if cfg.Scope.Name != "" {
		scope = fmt.Sprintf("%s %s", scope, cfg.Scope.Name)
	}
	return ok("the token can list the runners of the %s", scope)
}
