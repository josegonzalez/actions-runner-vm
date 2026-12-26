package api

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
)

// writeCertificate writes the certificate and key of httptest, and returns a
// client that trusts it.
func writeCertificate(t *testing.T, certFile, keyFile string) *http.Client {
	t.Helper()
	s := httptest.NewTLSServer(nil)
	defer s.Close()
	key, err := x509.MarshalPKCS8PrivateKey(s.TLS.Certificates[0].PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	for path, block := range map[string]*pem.Block{
		certFile: {Type: "CERTIFICATE", Bytes: s.Certificate().Raw},
		keyFile:  {Type: "PRIVATE KEY", Bytes: key},
	} {
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return s.Client()
}

func TestListenAndServe(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme, func(t *testing.T) {
			client := &http.Client{}
			defer func() { client.CloseIdleConnections() }()
			srv, s := setupTestServerWith(t, func(cfg *config.APIConfig) {
				if scheme == "https" {
					dir := t.TempDir()
					cfg.TLS = config.TLSConfig{Enabled: true, CertFile: filepath.Join(dir, "cert.pem"), KeyFile: filepath.Join(dir, "key.pem")}
					client = writeCertificate(t, cfg.TLS.CertFile, cfg.TLS.KeyFile)
				}
			})
			defer s.Close()
			client.Timeout = 10 * time.Second

			l, err := srv.Listen()
			if err != nil {
				t.Fatal(err)
			}
			served := make(chan error, 1)
			go func() { served <- srv.Serve(l) }()

			res, err := client.Get(scheme + "://" + l.Addr().String() + "/health")
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusOK {
				t.Errorf("Expected 200, got %d", res.StatusCode)
			}

			if err := srv.Shutdown(context.Background()); err != nil {
				t.Error(err)
			}
			if err := <-served; err != http.ErrServerClosed {
				t.Errorf("Expected %v, got %v", http.ErrServerClosed, err)
			}
			if _, err := net.Dial("tcp", l.Addr().String()); err == nil {
				t.Error("Expected the port to be closed")
			}
		})
	}
}

func TestListen_MissingCertificate(t *testing.T) {
	srv, s := setupTestServerWith(t, func(cfg *config.APIConfig) {
		missing := filepath.Join(t.TempDir(), "missing.pem")
		cfg.TLS = config.TLSConfig{Enabled: true, CertFile: missing, KeyFile: missing}
	})
	defer s.Close()
	if _, err := srv.Listen(); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Expected an error about the certificate, got %v", err)
	}
}

func TestListen_WrongCertificate(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	writeCertificate(t, certFile, keyFile)
	if err := os.WriteFile(keyFile, []byte("hunter2"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv, s := setupTestServerWith(t, func(cfg *config.APIConfig) {
		cfg.TLS = config.TLSConfig{Enabled: true, CertFile: certFile, KeyFile: keyFile}
	})
	defer func() { _ = s.Close() }()
	_, err := srv.Listen()
	if err == nil || !strings.Contains(err.Error(), certFile) || !strings.Contains(err.Error(), keyFile) || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("Expected an error with both paths and no contents, got %v", err)
	}
}
