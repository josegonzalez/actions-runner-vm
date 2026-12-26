package doctor

import (
	"context"
	"fmt"
	"strings"

	"github.com/josegonzalez/actions-runner-vm/internal/api"
	"github.com/josegonzalez/actions-runner-vm/internal/backend"
	"github.com/josegonzalez/actions-runner-vm/internal/shell"
)

// apiChecks has lines only if jobs or others on the network may be able to reach the
// API, and the configuration does not require a token.
func (d *doctor) apiChecks() []check {
	auth := backend.ResolveAuthMode(d.cfg, d.GOOS)
	jobs := len(auth.Open) > 0 && (auth.Default || auth.Mode != "required")
	network := api.OpenToNetwork(d.addr, auth.Mode)
	if !jobs && !network && !d.openName {
		return nil
	}
	return []check{{
		name: "API access", slow: "Report this at " + issues,
		run: func(context.Context) (results []Result) {
			if jobs {
				results = append(results, d.apiAccess(auth))
			}
			if network {
				results = append(results, d.openAPI("others on the network, and jobs, may be able to use the API at "+d.cfg.API.Listen, auth.Mode))
			} else if d.openName {
				r := d.openAPI("the name in api.listen, "+d.cfg.API.Listen+", also has an address that others on the network, and jobs, may be able to reach. "+
					"After another start, they could use the API", auth.Mode)
				r.Fix = "Use localhost or an IP address in api.listen, or s" + strings.TrimPrefix(r.Fix, "S")
				results = append(results, r)
			}
			return results
		},
	}}
}

func (d *doctor) apiAccess(auth backend.AuthMode) Result {
	reach := fmt.Sprintf("jobs of %s may be able to reach the API on this Mac", strings.Join(auth.Open, ", "))
	if auth.Default {
		where, command := "", d.createToken()
		if command == "" {
			where, command = ", in the directory where it is started", "arvm token create --scope admin"
		}
		r := ok("requests need a token, since %s. To create one as the user that runs the server%s:", reach, where)
		r.command = command
		return r
	}
	return d.openAPI(reach, auth.Mode)
}

// openAPI returns a warning that someone can use the API without a token.
func (d *doctor) openAPI(reach, mode string) Result {
	fix := "Set api.auth.mode to required"
	if command := d.createToken(); command != "" {
		fix += ". If you have no token yet, create one as the user that runs the server: " + command
	}
	return warning(fmt.Sprintf("%s without a token, since api.auth.mode is %s", reach, mode), fix)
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
