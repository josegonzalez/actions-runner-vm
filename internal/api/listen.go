package api

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"slices"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/hide"
)

// lookupTimeout limits how long a warning about a host name can delay the start.
const lookupTimeout = 2 * time.Second

// Listen opens the server's address, and reads the certificate if TLS is
// enabled. Requests wait until Serve is called.
func (s *Server) Listen() (net.Listener, error) {
	if s.cfg.TLS.Enabled {
		cert, err := loadCertificate(s.cfg.TLS)
		if err != nil {
			return nil, err
		}
		s.server.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}}
	}
	l, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return nil, err
	}
	warn := func(message string) {
		s.log.Warn().Str("listen", s.cfg.Listen).Str("mode", s.cfg.Auth.Mode).Msg(message)
	}
	if OpenToNetwork(l.Addr(), s.cfg.Auth.Mode) {
		warn("Others on the network, and jobs, may be able to use the API without a token, set api.auth.mode: required to prevent that")
	} else if NameOpenToNetwork(context.Background(), s.cfg) {
		warn("The name in api.listen also has an address that others on the network, and jobs, may be able to reach. " +
			"arvm can listen there after another start, and they could then use the API without a token. " +
			"Set api.auth.mode: required, or use an IP address or localhost in api.listen")
	}
	return l, nil
}

// OpenToNetwork reports whether others on the network may be able to use an API that
// listens on addr without a token. All addresses of the machine count as reachable,
// also if it has no other than loopback ones at the moment.
func OpenToNetwork(addr net.Addr, mode string) bool {
	tcp, ok := addr.(*net.TCPAddr)
	return ok && !isLoopback(tcp.IP, tcp.Zone) && mayOmitToken(mode)
}

// NameOpenToNetwork is OpenToNetwork for all addresses of a host name in api.listen,
// since the one that the server uses can change with each start. It is false if they
// cannot be found out in a short time.
func NameOpenToNetwork(ctx context.Context, cfg config.APIConfig) bool {
	host, _, err := net.SplitHostPort(cfg.Listen)
	if err != nil || host == "" || !mayOmitToken(cfg.Auth.Mode) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	return err == nil && slices.ContainsFunc(addrs, func(a net.IPAddr) bool { return !isLoopback(a.IP, a.Zone) })
}

// mayOmitToken reports whether some requests need no token.
func mayOmitToken(mode string) bool { return mode == "none" || mode == "optional" }

// isLoopback also knows the link-local address of the loopback interface, which
// localhost can have on a Mac.
func isLoopback(ip net.IP, zone string) bool {
	if ip.IsLoopback() || !ip.IsLinkLocalUnicast() || zone == "" {
		return ip.IsLoopback()
	}
	i, err := net.InterfaceByName(zone)
	return err == nil && i.Flags&net.FlagLoopback != 0
}

func loadCertificate(cfg config.TLSConfig) (tls.Certificate, error) {
	certificate, err := hide.ReadFile("api.tls.cert_file", cfg.CertFile)
	if err != nil {
		return tls.Certificate{}, err
	}
	key, err := hide.ReadFile("api.tls.key_file", cfg.KeyFile)
	if err != nil {
		return tls.Certificate{}, err
	}
	cert, err := tls.X509KeyPair(certificate, key)
	if err != nil {
		return cert, fmt.Errorf("cannot use the TLS certificate of %s with the key of %s: %w",
			hide.File("api.tls.cert_file", cfg.CertFile), hide.File("api.tls.key_file", cfg.KeyFile), err)
	}
	return cert, nil
}

// Serve answers requests until the server is shut down. It closes l.
func (s *Server) Serve(l net.Listener) error {
	// ServeTLS does not close it after some errors
	defer l.Close()
	s.log.Info().Str("addr", s.cfg.Listen).Msg("Starting API server")

	if s.cfg.TLS.Enabled {
		return s.server.ServeTLS(l, "", "")
	}
	return s.server.Serve(l)
}

// Shutdown gracefully shuts down the server.
func (s *Server) Shutdown(ctx context.Context) error {
	return s.server.Shutdown(ctx)
}
