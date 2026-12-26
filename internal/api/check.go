package api

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
)

// These can be replaced in tests.
var (
	// firstUnprivilegedPort is the first port that every user can listen on.
	firstUnprivilegedPort = 1024
	mayBind               = canBind
)

// CheckListen returns an error if Listen would fail for another reason than that
// the port is in use, which is normal while a server runs. It does not listen on
// the port itself, since that could keep a server from starting. Otherwise it returns
// the address that Listen would use, or nil if that is not known at the moment.
func CheckListen(ctx context.Context, cfg config.APIConfig) (net.Addr, error) {
	if cfg.TLS.Enabled {
		if _, err := loadCertificate(cfg.TLS); err != nil {
			return nil, err
		}
	}

	host, service, err := net.SplitHostPort(cfg.Listen)
	if err != nil {
		return nil, listenError(cfg.Listen, err)
	}
	port, err := net.DefaultResolver.LookupPort(ctx, "tcp", service)
	if err != nil {
		return nil, listenError(cfg.Listen, err)
	}

	// Any free port shows whether this machine has the address
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "tcp", net.JoinHostPort(host, "0"))
	if errors.Is(err, syscall.EADDRINUSE) {
		return nil, nil // No port is free at the moment
	}
	if err != nil {
		return nil, listenError(cfg.Listen, err)
	}
	addr := *l.Addr().(*net.TCPAddr)
	if err := l.Close(); err != nil {
		return nil, listenError(cfg.Listen, err)
	}

	addr.Port = port
	if port == 0 || port >= firstUnprivilegedPort || mayBind(addr) || isListening(ctx, addr) {
		return &addr, nil
	}
	return nil, listenError(cfg.Listen, os.ErrPermission)
}

func listenError(address string, err error) error {
	// The address in it can have the port 0
	var op *net.OpError
	if errors.As(err, &op) {
		err = op.Err
	}
	return fmt.Errorf("the API cannot listen on %s: %w", address, err)
}

// canBind reports whether this user may use a port. It only returns false if the
// system says that the user may not. The socket never listens, so that a server
// can start meanwhile.
func canBind(addr net.TCPAddr) bool {
	family := syscall.AF_INET6
	var sa syscall.Sockaddr
	if ip := addr.IP.To4(); ip != nil {
		family = syscall.AF_INET
		sa = &syscall.SockaddrInet4{Port: addr.Port, Addr: [4]byte(ip)}
	} else {
		sa = &syscall.SockaddrInet6{Port: addr.Port, Addr: [16]byte(addr.IP.To16())}
	}
	fd, err := syscall.Socket(family, syscall.SOCK_STREAM, 0)
	if err != nil {
		return true
	}
	defer func() { _ = syscall.Close(fd) }()
	syscall.CloseOnExec(fd)
	if err := syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); err != nil {
		return true
	}
	return !errors.Is(syscall.Bind(fd, sa), os.ErrPermission)
}

// isListening reports whether a server already uses an address. It may have a
// permission that this user lacks.
func isListening(ctx context.Context, addr net.TCPAddr) bool {
	d := net.Dialer{Timeout: time.Second}
	conn, err := d.DialContext(ctx, "tcp", addr.String())
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}
