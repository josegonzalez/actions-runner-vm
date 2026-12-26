package doctor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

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
		run:  func(ctx context.Context) []Result { return []Result{d.configuration(ctx)} },
	}
}

// configuration makes the checks of arvm serve that need nothing but the
// configuration and the files that it names.
func (d *doctor) configuration(ctx context.Context) Result {
	cfg, path, err := d.Load()
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return problem(err.Error(), d.otherUser(path))
		}
		return problem(err.Error(), "Correct this, or give the right file with --config. See "+docs+"configuration.md")
	}
	learned := func() {
		d.cfg, d.path = cfg, path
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
		{func() error { return d.files(cfg.Pools) }, "Correct the path, or let the user that runs the server read the file"},
		{coordinator, "Correct the backend in " + file + ". See " + docs + "backends.md"},
		{func() error { return d.listen(ctx, cfg.API) }, "Correct api.listen or api.tls, or let the user that runs the server use the port or read the files. See " + docs + "configuration.md#api"},
	} {
		if err := step.check(); err != nil {
			r := problem(err.Error(), step.fix)
			r.learned = learned
			return r
		}
	}
	r := ok("%s", path)
	r.learned = learned
	return r
}

// files is server.CheckFiles, but does not print a value that is not a path.
func (d *doctor) files(pools []config.PoolConfig) error {
	err := server.CheckFiles(pools)
	if err == nil {
		return nil
	}
	for _, p := range pools {
		if !d.isPath(p.Instance.UserData) {
			return fmt.Errorf("instance.user_data of pool %s is not the path of a file that can be read", p.Name)
		}
		if !d.isPath(p.Instance.SetupScript) {
			return fmt.Errorf("instance.setup_script of pool %s is not the path of a file that can be read", p.Name)
		}
	}
	return err
}

// listen is api.CheckListen, but does not print values that are not a path or an
// address.
func (d *doctor) listen(ctx context.Context, cfg config.APIConfig) error {
	err := api.CheckListen(ctx, cfg)
	switch {
	case err == nil:
		return nil
	case !isAddress(cfg.Listen):
		return errors.New("api.listen is not an address with a known port")
	case !d.isPath(cfg.TLS.CertFile):
		return errors.New("api.tls.cert_file is not the path of a file that can be read")
	case !d.isPath(cfg.TLS.KeyFile):
		return errors.New("api.tls.key_file is not the path of a file that can be read")
	}
	return err
}
