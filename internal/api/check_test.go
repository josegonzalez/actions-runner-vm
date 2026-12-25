package api

import (
	"net"
	"os"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
)

// The checks must not keep a server from starting, or fail while one runs.
func TestCheckListen_Port(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.APIConfig{Listen: l.Addr().String()}
	if err := CheckListen(t.Context(), cfg); err != nil {
		t.Errorf("Expected no error for a port that is in use, got %v", err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if err := CheckListen(t.Context(), cfg); err != nil {
		t.Errorf("Expected no error, got %v", err)
	}
	if l, err = net.Listen("tcp", cfg.Listen); err != nil {
		t.Fatalf("Expected the port to be free, got %v", err)
	}
	_ = l.Close()
}

// CheckListen has the same result as listening on a port that needs a permission.
func TestCheckListen_PrivilegedPort(t *testing.T) {
	const address = "127.0.0.1:1"
	l, err := net.Listen("tcp", address)
	if err == nil {
		_ = l.Close()
	}
	got := CheckListen(t.Context(), config.APIConfig{Listen: address})
	if (got == nil) != (err == nil) {
		t.Errorf("Expected the same as %v, got %v", err, got)
	}
	if err != nil && !strings.Contains(got.Error(), "cannot listen on "+address+": "+os.ErrPermission.Error()) {
		t.Errorf("Expected an error about the permission, got %v", got)
	}
}
