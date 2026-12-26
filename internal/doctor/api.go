package doctor

import (
	"context"
	"fmt"
	"strings"

	"github.com/josegonzalez/actions-runner-vm/internal/backend"
	"github.com/josegonzalez/actions-runner-vm/internal/shell"
)

// apiChecks has a line only if jobs may be able to reach the API and the
// configuration does not require a token.
func (d *doctor) apiChecks() []check {
	auth := backend.ResolveAuthMode(d.cfg, d.GOOS)
	if len(auth.Open) == 0 || !auth.Default && auth.Mode == "required" {
		return nil
	}
	return []check{{
		name: "API access", slow: "Report this at " + issues,
		run: func(context.Context) []Result { return []Result{d.apiAccess(auth)} },
	}}
}

func (d *doctor) apiAccess(auth backend.AuthMode) Result {
	reach := fmt.Sprintf("jobs of %s may be able to reach the API on this Mac", strings.Join(auth.Open, ", "))
	command := d.createToken()
	if auth.Default {
		where := ""
		if command == "" {
			where, command = ", in the directory where it is started", "arvm token create --scope admin"
		}
		r := ok("requests need a token, since %s. To create one as the user that runs the server%s:", reach, where)
		r.command = command
		return r
	}
	fix := "Set api.auth.mode to required"
	if command != "" {
		fix += ". If you have no token yet, create one as the user that runs the server: " + command
	}
	return warning(fmt.Sprintf("%s without a token, since api.auth.mode is %s", reach, auth.Mode), fix)
}

// createToken returns a command that creates an admin token, or nothing if it cannot
// be printed as it is.
func (d *doctor) createToken() string {
	dir, words := shell.CreateToken(d.Program, d.path, d.cfg.Database.Path)
	command := d.shell(words...)
	if command == "" || d.clean(dir) != dir {
		return ""
	}
	return shell.In(dir, command)
}
