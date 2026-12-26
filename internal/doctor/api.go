package doctor

import (
	"context"
	"fmt"
	"strings"

	"github.com/josegonzalez/actions-runner-vm/internal/backend"
)

// apiChecks has a line only if jobs can reach the API and the configuration does
// not require a token.
func (d *doctor) apiChecks() []check {
	machine := *d.Machine
	machine.GOOS = d.GOOS
	auth := backend.ResolveAuthMode(d.cfg, machine)
	if len(auth.Open) == 0 || !auth.Default && auth.Mode == "required" {
		return nil
	}
	return []check{{
		name: "API access", slow: "Report this at " + issues,
		run: func(context.Context) []Result { return []Result{d.apiAccess(auth)} },
	}}
}

func (d *doctor) apiAccess(auth backend.AuthMode) Result {
	reach := fmt.Sprintf("jobs of %s can reach the API on this Mac", strings.Join(auth.Open, ", "))
	if auth.Default {
		return ok("requests need a token, since %s. arvm token create creates one", reach)
	}
	fix := "Set api.auth.mode to required"
	if command := d.command(d.path, "token", "create", "--name", "admin", "--scope", "admin"); command != "" {
		fix += ". If you have no token yet, create one as the user that runs the server: " + command
	}
	return warning(fmt.Sprintf("%s without a token, since api.auth.mode is %s", reach, auth.Mode), fix)
}
