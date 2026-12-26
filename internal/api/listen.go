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
	return net.Listen("tcp", s.cfg.Listen)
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
