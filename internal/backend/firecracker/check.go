package firecracker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"syscall"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/cli"
)

var (
	// These can be replaced in tests.
	kvmDevice     = "/dev/kvm"
	ipForwardFile = "/proc/sys/net/ipv4/ip_forward"
	geteuid       = os.Geteuid
)

// checkHost returns what the program prints as its version, or an error if the
// program, KVM or the kernel is missing.
func (b *Backend) checkHost(ctx context.Context) (version []byte, err error) {
	version, err = cli.Output(ctx, exec.CommandContext(ctx, b.binary, "--version"), cli.ShortAnswer)
	if err != nil {
		return nil, fmt.Errorf("firecracker not available: %w", err)
	}
	if _, err := os.Stat(kvmDevice); err != nil {
		return nil, fmt.Errorf("%s not available: %w", kvmDevice, err)
	}
	if _, err := os.Stat(b.kernel); err != nil {
		return nil, fmt.Errorf("firecracker kernel not found: %w", err)
	}
	return version, nil
}

// Check returns an error if Initialize would fail, as far as that shows without
// changing the host. It does not look at the directories, since data_dir can be
// missing until arvm starts.
func (b *Backend) Check(ctx context.Context) error {
	if _, err := b.checkHost(ctx); err != nil {
		return err
	}
	if geteuid() != 0 {
		return errors.New("the firecracker backend needs root, but this user is not root")
	}

	var programs []string
	if _, err := os.Stat(b.keyPath()); errors.Is(err, fs.ErrNotExist) {
		programs = append(programs, "ssh-keygen")
	}
	if b.nat {
		programs = append(programs, "sysctl", "iptables")
	}
	for _, name := range programs {
		if _, err := exec.LookPath(name); err != nil {
			return err
		}
	}
	if b.nat {
		const writable = 2 // W_OK
		if err := syscall.Access(ipForwardFile, writable); err != nil {
			return fmt.Errorf("arvm cannot enable IP forwarding: %w", &fs.PathError{Op: "write", Path: ipForwardFile, Err: err})
		}
	}
	return nil
}
