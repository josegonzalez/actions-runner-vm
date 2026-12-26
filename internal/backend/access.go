package backend

import (
	"net"
	"net/netip"
	"os"
	"runtime"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/docker"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/orbstack"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// Machine is what the default of api.auth.mode depends on, besides the backends.
type Machine struct {
	GOOS     string
	Hostname string
	Addrs    []netip.Addr
}

// ThisMachine describes the machine that arvm runs on. What cannot be found out is
// empty.
func ThisMachine() Machine {
	m := Machine{GOOS: runtime.GOOS}
	m.Hostname, _ = os.Hostname()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		m.Hostname = "" // No other machine can be told apart from this one
	}
	for _, a := range addrs {
		if prefix, err := netip.ParsePrefix(a.String()); err == nil {
			m.Addrs = append(m.Addrs, prefix.Addr().Unmap().WithZone(""))
		}
	}
	return m
}

// AuthMode is the result of the setting api.auth.mode.
type AuthMode struct {
	// Mode is none, optional or required
	Mode string
	// Default is set if the configuration does not have the setting
	Default bool
	// Open has the names of the backends whose jobs can reach the API although it
	// only listens on localhost. That needs a Mac: its containers and machines are
	// connected to servers on the Mac, unless they are isolated.
	Open []string
}

// ResolveAuthMode returns when requests to the API need a token. The default is
// required if jobs can reach the API.
func ResolveAuthMode(cfg *config.Config, m Machine) AuthMode {
	auth := AuthMode{Mode: cfg.API.Auth.Mode}
	for _, b := range cfg.Backends {
		if m.GOOS == "darwin" && openToMac(b, m) {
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

func openToMac(b config.BackendConfig, m Machine) bool {
	switch types.BackendType(b.Type) {
	case types.BackendDocker:
		return !docker.IsRemote(b.Remote, m.Hostname, m.Addrs)
	case types.BackendOrbstack:
		return !orbstack.IsolatesNetwork(b.Settings)
	}
	return false
}
