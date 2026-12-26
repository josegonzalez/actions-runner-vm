package api

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/hide"
)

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
	if OpenToNetwork(l.Addr(), s.cfg.Auth.Mode) {
		s.log.Warn().Str("listen", s.cfg.Listen).Str("mode", s.cfg.Auth.Mode).
			Msg("Others on the network may be able to use the API without a token, set api.auth.mode: required to prevent that")
	}
	return l, nil
}

// OpenToNetwork reports whether others on the network may be able to use an API that
// listens on addr without a token. All addresses of the machine count as reachable,
// also if it has no other than loopback ones at the moment.
func OpenToNetwork(addr net.Addr, mode string) bool {
	tcp, ok := addr.(*net.TCPAddr)
	return ok && !tcp.IP.IsLoopback() && (mode == "none" || mode == "optional")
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
		return cert, fmt.Errorf("cannot use the TLS certificate of api.tls.cert_file with the key of api.tls.key_file: %w", err)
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
