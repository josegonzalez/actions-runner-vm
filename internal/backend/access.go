package backend

import (
	"github.com/josegonzalez/actions-runner-vm/internal/backend/orbstack"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// AuthMode is the result of the setting api.auth.mode.
type AuthMode struct {
	// Mode is none, optional or required
	Mode string
	// Default is set if the configuration does not have the setting
	Default bool
	// Open has the names of the backends whose jobs may be able to reach the API
	// although it only listens on localhost
	Open []string
}

// ResolveAuthMode returns when requests to the API need a token. The default is
// required if jobs may be able to reach the API.
func ResolveAuthMode(cfg *config.Config, goos string) AuthMode {
	auth := AuthMode{Mode: cfg.API.Auth.Mode}
	for _, b := range cfg.Backends {
		if goos == "darwin" && mayReachMac(b) {
			auth.Open = append(auth.Open, b.Name)
		}
	}
	if auth.Mode == "" {
		auth.Mode, auth.Default = "optional", true
		if len(auth.Open) > 0 {
			auth.Mode = "required"
		}
	}
	return auth
}

// mayReachMac reports whether jobs of a backend may be able to connect to servers
// that only listen on this Mac's localhost. Programs that run containers and machines
// on a Mac pass such connections on. Any host can be one of them, since a remote can
// be another name or an address of this Mac, or of a machine on it.
func mayReachMac(b config.BackendConfig) bool {
	return types.BackendType(b.Type) != types.BackendOrbstack || !orbstack.IsolatesNetwork(b.Settings)
}
