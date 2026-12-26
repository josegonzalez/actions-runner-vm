package doctor

import (
	"context"
	"errors"
	"io/fs"
	"net"

	"github.com/josegonzalez/actions-runner-vm/internal/api"
	"github.com/josegonzalez/actions-runner-vm/internal/backend"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/server"
)

// serviceUser is the user of the service in the docs.
const serviceUser = "arvm"

func (d *doctor) configurationCheck() check {
	return check{
		name: "configuration",
		slow: "Check the disk or network file system of the files that the configuration names, and whether the host name in api.listen can be resolved",
		run:  func(ctx context.Context) []Result { return d.configuration(ctx) },
	}
}

// configuration makes the checks of arvm serve that need nothing but the
// configuration and the files that it names.
func (d *doctor) configuration(ctx context.Context) []Result {
	cfg, path, err := d.Load()
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return []Result{problem(err.Error(), d.otherUser(path))}
		}
		return []Result{problem(err.Error(), "Correct this, or give the right file with --config. See "+docs+"configuration.md")}
	}
	var addr net.Addr
	var openName bool
	learned := func() {
		d.cfg, d.path, d.addr, d.openName = cfg, path, addr, openName
		d.addConfigSecrets(cfg)
	}

	file := d.clean(path)
	coordinator := func() error {
		_, err := backend.NewCoordinator(cfg.Backends, metrics.New(), d.quiet)
		return err
	}
	apiURL := func() error {
		_, err := cfg.GitHub.Server()
		return err
	}
	for _, step := range []struct {
		check func() error
		fix   string
	}{
		{cfg.Validate, "Correct the setting in " + file + ". See " + docs + "configuration.md"},
		{apiURL, "Correct github.api_url, or remove it for github.com"},
		{func() error { return server.CheckFiles(cfg.Backends, cfg.Pools) }, "Correct the path or the file, or let the user that runs the server read it"},
		{coordinator, "Correct the backend in " + file + ". See " + docs + "backends.md"},
		{func() (err error) { addr, err = d.listen(ctx, cfg.API); return err }, "Correct api.listen or api.tls, or let the user that runs the server use the port or read the files. See " + docs + "configuration.md#api"},
	} {
		if err := step.check(); err != nil {
			r := problem(err.Error(), step.fix)
			r.learned = learned
			return []Result{r}
		}
	}
	listen := cfg.API
	listen.Auth.Mode = backend.ResolveAuthMode(cfg, d.GOOS).Mode
	openName = api.NameOpenToNetwork(ctx, listen)
	r := ok("%s", path)
	r.learned = learned
	results := []Result{r}
	for _, text := range cfg.KeepFailedWarnings() {
		results = append(results, warning(text, "Raise the limit, or remove keep_failed. See "+docs+"configuration.md#keep-the-machine-of-a-failed-job"))
	}
	return results
}

// listen is api.CheckListen, but does not print a value that is not an address.
func (d *doctor) listen(ctx context.Context, cfg config.APIConfig) (net.Addr, error) {
	addr, err := api.CheckListen(ctx, cfg)
	if err != nil && !isAddress(cfg.Listen) {
		return nil, errors.New("api.listen is not an address with a known port")
	}
	return addr, err
}
