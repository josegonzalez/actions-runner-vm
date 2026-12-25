package api

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
)

// Listen opens the server's address, and reads the certificate if TLS is
// enabled. Requests wait until Serve is called.
func (s *Server) Listen() (net.Listener, error) {
	if s.cfg.TLS.Enabled {
		cert, err := tls.LoadX509KeyPair(s.cfg.TLS.CertFile, s.cfg.TLS.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("failed to load the TLS certificate: %w", err)
		}
		s.server.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}}
	}
	return net.Listen("tcp", s.cfg.Listen)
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
