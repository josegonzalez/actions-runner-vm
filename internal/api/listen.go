package api

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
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
	cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return cert, fmt.Errorf("failed to load the TLS certificate: %w", err)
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
