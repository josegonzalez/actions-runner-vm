package api

import (
	"bytes"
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
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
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

// The server and arvm doctor warn in the same cases.
func TestListen_WarnsWithoutToken(t *testing.T) {
	hosts := map[string]bool{ // Whether others on the network may reach it
		"127.0.0.1": false, "localhost": false, "[::1]": false, "127.1": false,
		"": true, "0.0.0.0": true, "[::]": true, "0": true,
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		if ip := a.(*net.IPNet).IP; ip.IsGlobalUnicast() {
			hosts[strings.TrimSuffix(net.JoinHostPort(ip.String(), ""), ":")] = true
		}
	}
	for host, reachable := range hosts {
		for _, mode := range []string{"none", "optional", "required"} {
			for _, withTLS := range []bool{false, true} {
				srv, s := setupTestServerWith(t, func(cfg *config.APIConfig) {
					cfg.Listen, cfg.Auth.Mode = host+":0", mode
					if withTLS {
						dir := t.TempDir()
						cfg.TLS = config.TLSConfig{Enabled: true, CertFile: filepath.Join(dir, "cert.pem"), KeyFile: filepath.Join(dir, "key.pem")}
						writeCertificate(t, cfg.TLS.CertFile, cfg.TLS.KeyFile)
					}
				})
				var log bytes.Buffer
				srv.log = logging.NewWithOutput("info", &log)
				l, err := srv.Listen()
				s.Close()
				if err != nil {
					t.Logf("This machine has no %s: %v", host, err)
					continue
				}
				_ = l.Close()
				want := 0
				if reachable && mode != "required" {
					want = 1
				}
				if got := strings.Count(log.String(), "Others on the network may be able to use the API without a token"); got != want {
					t.Errorf("%q, %s: expected %d warnings, got %s", host, mode, want, log.String())
				}
				if want == 1 && (!strings.Contains(log.String(), `"listen":"`+host+`:0"`) || !strings.Contains(log.String(), `"mode":"`+mode+`"`)) {
					t.Errorf("Expected the address %s and the mode %s in %s", host, mode, log.String())
				}
				if addr, err := CheckListen(t.Context(), srv.cfg); err != nil || OpenToNetwork(addr, mode) != (want == 1) {
					t.Errorf("%q, %s: expected the same from CheckListen, got %v, %v", host, mode, addr, err)
				}
			}
		}
	}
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
