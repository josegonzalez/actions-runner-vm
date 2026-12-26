package api

import (
	"errors"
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
	if _, err := CheckListen(t.Context(), cfg); err != nil {
		t.Errorf("Expected no error for a port that is in use, got %v", err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := CheckListen(t.Context(), cfg); err != nil {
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
	_, got := CheckListen(t.Context(), config.APIConfig{Listen: address})
	if (got == nil) != (err == nil) {
		t.Errorf("Expected the same as %v, got %v", err, got)
	}
	if err != nil && !strings.Contains(got.Error(), "cannot listen on "+address+": "+os.ErrPermission.Error()) {
		t.Errorf("Expected an error about the permission, got %v", got)
	}
}

// A server that listens on a port has a permission that this user can lack.
func TestCheckListen_ServerHasPermission(t *testing.T) {
	savedPort, savedBind := firstUnprivilegedPort, mayBind
	t.Cleanup(func() { firstUnprivilegedPort, mayBind = savedPort, savedBind })
	firstUnprivilegedPort = 1 << 16
	mayBind = func(net.TCPAddr) bool { return false }

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.APIConfig{Listen: l.Addr().String()}
	if _, err := CheckListen(t.Context(), cfg); err != nil {
		t.Errorf("Expected no error while a server listens, got %v", err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := CheckListen(t.Context(), cfg); !errors.Is(err, os.ErrPermission) {
		t.Errorf("Expected a missing permission, got %v", err)
	}
	mayBind = func(net.TCPAddr) bool { return true }
	if _, err := CheckListen(t.Context(), cfg); err != nil {
		t.Errorf("Expected no error, got %v", err)
	}
}

func TestCanBind(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := *l.Addr().(*net.TCPAddr)
	if !canBind(addr) {
		t.Error("Expected a port in use not to be a missing permission")
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if !canBind(addr) {
		t.Error("Expected no missing permission for a free port")
	}

	addr.Port = 1
	l, err = net.Listen("tcp", addr.String())
	if err == nil {
		_ = l.Close()
	}
	if got, want := canBind(addr), !errors.Is(err, os.ErrPermission); got != want {
		t.Errorf("Expected %v for port 1, where listening returns %v, got %v", want, err, got)
	}
}
