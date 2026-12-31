// Package firecracker implements a backend that runs runners as Firecracker
// microVMs on the local host. It manages root filesystems, TAP networking and
// command execution over SSH, since Firecracker itself only provides the VMM.
package firecracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/cli"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/cloudinit"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/naming"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

const (
	// DefaultDataDir is used when no data_dir setting is given.
	DefaultDataDir = "/var/lib/arvm/firecracker"
	// DefaultBootArgs are the kernel arguments used when none are configured.
	DefaultBootArgs = "console=ttyS0 reboot=k panic=1 pci=off"
	// DefaultSubnet is split into one /30 per VM.
	DefaultSubnet = "172.16.0.0/16"
	// DefaultNameserver is written to the guest's resolv.conf.
	DefaultNameserver = "1.1.1.1"

	defaultDiskGB   = 10
	defaultMemoryMB = 1024
	tapPrefix       = "arvmfc"
	sshUser         = "root"
	blockSize       = 4096
	gib             = int64(1) << 30

	// consoleLogLimit is the size above which a console log is emptied.
	consoleLogLimit = int64(16) << 20
	// consoleLogInterval is how often the size of the console logs is checked.
	consoleLogInterval = 10 * time.Second

	// cleanupLimit is how long cleaning up after a failed creation or conversion
	// may take.
	cleanupLimit = time.Minute
)

var (
	kernelSetting = types.BackendSetting{
		Name:        "kernel",
		Description: "Path to the guest kernel.",
		Required:    true,
	}
	binarySetting = types.BackendSetting{
		Name:        "firecracker",
		Description: "Path to the Firecracker binary.",
		Default:     "firecracker",
	}
	bootArgsSetting = types.BackendSetting{
		Name:        "boot_args",
		Description: "Kernel arguments. arvm appends ip=.",
		Default:     DefaultBootArgs,
	}
	subnetSetting = types.BackendSetting{
		Name:        "subnet",
		Description: "IPv4 subnet, split into one /30 per VM. Change it if it overlaps with your network.",
		Default:     DefaultSubnet,
	}
	nameserverSetting = types.BackendSetting{
		Name:        "nameserver",
		Description: "DNS server for the guests.",
		Default:     DefaultNameserver,
	}
	natSetting = types.BackendSetting{
		Name:        "nat",
		Description: "Enable IP forwarding and NAT for the subnet.",
		Default:     "true",
		Bool:        true,
	}
	dataDirSetting = types.BackendSetting{
		Name:        "data_dir",
		Description: "Where keys, cached images and VM files are kept. Defaults to the directory firecracker in global.data_dir.",
	}
)

// Settings are the backend settings that the configuration can contain.
var Settings = []types.BackendSetting{
	kernelSetting, binarySetting, bootArgsSetting, subnetSetting, nameserverSetting, natSetting, dataDirSetting,
}

// Backend implements the Firecracker backend.
type Backend struct {
	name       string
	kernel     string
	binary     string
	bootArgs   string
	nameserver string
	dataDir    string
	subnet     *net.IPNet
	nat        bool
	cfg        config.BackendConfig
	log        *logging.Logger

	// mu guards instance index allocation
	mu sync.Mutex

	cleanupLimit time.Duration

	imageMu    sync.Mutex
	imageLocks map[string]chan struct{} // Hold a value while they are locked
}

// meta is the per-instance state persisted to meta.json.
type meta struct {
	Index     int       `json:"index"`
	Tap       string    `json:"tap"`
	GuestIP   string    `json:"guest_ip"`
	HostIP    string    `json:"host_ip"`
	PID       int       `json:"pid"`
	CreatedAt time.Time `json:"created_at"`
	StartedAt time.Time `json:"started_at"`
	// Server is the mark of the server that created the VM, see naming.Mark
	Server string `json:"server,omitempty"`
}

// New creates a new Firecracker backend.
func New(cfg config.BackendConfig, log *logging.Logger) (*Backend, error) {
	if cfg.Remote != "" {
		return nil, fmt.Errorf("firecracker backend does not support remote hosts")
	}

	kernel := kernelSetting.Get(cfg.Settings)
	if kernel == "" {
		return nil, fmt.Errorf("firecracker backend requires settings.kernel")
	}

	cidr := subnetSetting.Get(cfg.Settings)
	_, subnet, err := net.ParseCIDR(cidr)
	if err != nil || subnet.IP.To4() == nil {
		return nil, fmt.Errorf("invalid firecracker subnet: %s", cidr)
	}
	// Keep TAP names under the 15 character interface name limit
	if ones, _ := subnet.Mask.Size(); ones < 8 || ones > 30 {
		return nil, fmt.Errorf("firecracker subnet prefix must be between /8 and /30: %s", subnet)
	}

	nat, err := strconv.ParseBool(natSetting.Get(cfg.Settings))
	if err != nil {
		return nil, fmt.Errorf("invalid firecracker nat setting: %w", err)
	}

	dataDir := dataDirSetting.Get(cfg.Settings)
	if dataDir == "" {
		dataDir = DefaultDataDir
	}
	dataDir, err = filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("invalid firecracker data_dir: %w", err)
	}

	return &Backend{
		name:       cfg.Name,
		kernel:     kernel,
		binary:     binarySetting.Get(cfg.Settings),
		bootArgs:   bootArgsSetting.Get(cfg.Settings),
		nameserver: nameserverSetting.Get(cfg.Settings),
		dataDir:    dataDir,
		subnet:     subnet,
		nat:        nat,
		cfg:        cfg,
		log:        log,
		imageLocks: make(map[string]chan struct{}),

		cleanupLimit: cleanupLimit,
	}, nil
}

func (b *Backend) Type() types.BackendType {
	return types.BackendFirecracker
}

func (b *Backend) Name() string {
	return b.name
}

// InstanceSettings returns the instance settings that the backend applies.
func (b *Backend) InstanceSettings() []types.InstanceSetting {
	return []types.InstanceSetting{types.SettingCPUs, types.SettingMemoryMB, types.SettingDiskGB, types.SettingUserData,
		types.SettingDiskMBPerSecond, types.SettingNetworkMbitPerSecond}
}

// OnThisHost is always true, since the backend has no remote.
func (b *Backend) OnThisHost(context.Context) bool { return true }

// CreatesLocally reports that all steps of Create run on this host and end with it.
func (b *Backend) CreatesLocally() bool { return true }

func (b *Backend) keyPath() string      { return filepath.Join(b.dataDir, "id_ed25519") }
func (b *Backend) imagesDir() string    { return filepath.Join(b.dataDir, "images") }
func (b *Backend) instancesDir() string { return filepath.Join(b.dataDir, "instances") }
func mountPoint(dir string) string      { return filepath.Join(dir, "mnt") }
func (b *Backend) instanceDir(n string) string {
	return filepath.Join(b.instancesDir(), n)
}

// run executes a command and includes its output in any error.
func run(ctx context.Context, name string, args ...string) error {
	output, err := cli.CombinedOutput(ctx, exec.CommandContext(ctx, name, args...))
	if err != nil {
		return fmt.Errorf("%s %s: %w, output: %s", name, strings.Join(args, " "), err, cli.Printable(output))
	}
	return nil
}

// cleanupContext returns a context for cleaning up after something that failed,
// possibly because ctx ended.
func (b *Backend) cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), b.cleanupLimit)
}

func (b *Backend) Initialize(ctx context.Context) error {
	output, err := b.checkHost(ctx)
	if err != nil {
		return err
	}

	for _, dir := range []string{b.imagesDir(), b.instancesDir()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("failed to create %s: %w", dir, err)
		}
	}

	if _, err := os.Stat(b.keyPath()); os.IsNotExist(err) {
		if err := run(ctx, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "arvm", "-f", b.keyPath()); err != nil {
			return fmt.Errorf("failed to generate ssh key: %w", err)
		}
	}

	if b.nat {
		if err := b.setupNAT(ctx); err != nil {
			return err
		}
	}

	version := strings.SplitN(strings.TrimSpace(string(output)), "\n", 2)[0]
	b.log.Info().Str("version", version).Str("data_dir", b.dataDir).Str("subnet", b.subnet.String()).Msg("Firecracker initialized")
	return nil
}

// setupNAT enables forwarding and masquerading for the VM subnet.
func (b *Backend) setupNAT(ctx context.Context) error {
	if err := run(ctx, "sysctl", "-w", "net.ipv4.ip_forward=1"); err != nil {
		return fmt.Errorf("failed to enable ip forwarding: %w", err)
	}

	subnet := b.subnet.String()
	if err := ensureRule(ctx, "nat", "POSTROUTING", false, "-s", subnet, "!", "-d", subnet, "-j", "MASQUERADE"); err != nil {
		return err
	}

	// Docker sets the FORWARD policy to DROP, so accept VM traffic explicitly
	chain := "FORWARD"
	if run(ctx, "iptables", "-n", "-L", "DOCKER-USER") == nil {
		chain = "DOCKER-USER"
	}
	if err := ensureRule(ctx, "filter", chain, true, "-s", subnet, "-j", "ACCEPT"); err != nil {
		return err
	}
	return ensureRule(ctx, "filter", chain, true, "-d", subnet, "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT")
}

// ensureRule adds an iptables rule unless it already exists.
func ensureRule(ctx context.Context, table, chain string, insert bool, rule ...string) error {
	check := append([]string{"-t", table, "-C", chain}, rule...)
	if run(ctx, "iptables", check...) == nil {
		return nil
	}
	op := "-A"
	if insert {
		op = "-I"
	}
	if err := run(ctx, "iptables", append([]string{"-t", table, op, chain}, rule...)...); err != nil {
		return fmt.Errorf("failed to add iptables rule: %w", err)
	}
	return nil
}

func (b *Backend) Create(ctx context.Context, spec types.InstanceSpec) (*types.Instance, error) {
	if !validName(spec.Name) {
		return nil, fmt.Errorf("invalid instance name: %q", spec.Name)
	}

	b.log.Info().Str("name", spec.Name).Str("image", spec.Image).Msg("Creating Firecracker VM")

	m, err := b.allocate(spec.Name, naming.Mark(spec.Server, spec.Name))
	if err != nil {
		return nil, err
	}

	if err := b.provision(ctx, spec, m); err != nil {
		cleanupCtx, cancel := b.cleanupContext(ctx)
		defer cancel()
		if removeErr := b.remove(cleanupCtx, spec.Name, m); removeErr != nil {
			b.log.Warn().Err(removeErr).Str("name", spec.Name).Msg("Failed to clean up after a failed creation")
		}
		return nil, err
	}

	// A VM that fails here is kept, since its console log can have the reason
	if spec.UserData != "" {
		if err := cloudinit.WaitFromBoot(ctx, b.Exec, spec.Name); err != nil {
			return nil, err
		}
	}

	return b.Get(ctx, spec.Name)
}

// provision builds the VM's disk and network and boots it.
func (b *Backend) provision(ctx context.Context, spec types.InstanceSpec, m *meta) error {
	dir := b.instanceDir(spec.Name)

	src, err := b.resolveImage(ctx, spec.Image)
	if err != nil {
		return err
	}

	rootfs := filepath.Join(dir, "rootfs.ext4")
	if err := run(ctx, "cp", "--reflink=auto", "--sparse=always", src, rootfs); err != nil {
		return fmt.Errorf("failed to copy rootfs: %w", err)
	}
	if err := growRootfs(ctx, rootfs, targetSize(spec.DiskGB)); err != nil {
		return err
	}
	if err := b.injectFiles(ctx, dir, rootfs, spec); err != nil {
		return err
	}
	if err := setupTap(ctx, m); err != nil {
		return err
	}

	vm, err := b.vmConfig(spec, m)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "vm.json"), vm, 0o600); err != nil {
		return fmt.Errorf("failed to write vm config: %w", err)
	}

	return b.launch(dir, m)
}

// allocate reserves the lowest free subnet index and creates the instance
// directory with its meta.json, which has the mark, while holding the lock.
func (b *Backend) allocate(name, mark string) (*meta, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if err := os.MkdirAll(b.instancesDir(), 0o700); err != nil {
		return nil, fmt.Errorf("failed to create instances dir: %w", err)
	}
	entries, err := os.ReadDir(b.instancesDir())
	if err != nil {
		return nil, fmt.Errorf("failed to list instances: %w", err)
	}

	var used []int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(b.instancesDir(), e.Name(), "meta.json"))
		if os.IsNotExist(err) {
			// Only an instance being removed has no meta.json
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("failed to read meta for %s: %w", e.Name(), err)
		}
		m, err := parseMeta(data)
		if err != nil {
			return nil, fmt.Errorf("failed to parse meta for %s: %w", e.Name(), err)
		}
		used = append(used, m.Index)
	}

	m, err := b.newMeta(allocateIndex(used))
	if err != nil {
		return nil, err
	}

	m.Server = mark

	dir := b.instanceDir(name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, fmt.Errorf("failed to create instance dir: %w", err)
	}
	if err := writeMeta(dir, m); err != nil {
		return nil, errors.Join(err, os.RemoveAll(dir))
	}
	return m, nil
}

// newMeta builds the network state for a subnet index.
func (b *Backend) newMeta(index int) (*meta, error) {
	host, guest, err := addressesFor(b.subnet, index)
	if err != nil {
		return nil, err
	}
	return &meta{
		Index:     index,
		Tap:       fmt.Sprintf("%s%d", tapPrefix, index),
		GuestIP:   guest.String(),
		HostIP:    host.String(),
		CreatedAt: time.Now(),
	}, nil
}

// resolveImage returns the path of an ext4 rootfs for an image, converting
// and caching OCI images.
func (b *Backend) resolveImage(ctx context.Context, image string) (string, error) {
	if isImagePath(image) {
		if _, err := os.Stat(image); err != nil {
			return "", fmt.Errorf("rootfs not found: %w", err)
		}
		return image, nil
	}

	id, err := imageID(ctx, image)
	if err != nil {
		if err := run(ctx, "docker", "pull", image); err != nil {
			return "", fmt.Errorf("failed to pull image: %w", err)
		}
		if id, err = imageID(ctx, image); err != nil {
			return "", err
		}
	}

	lock := b.imageLock(id)
	select {
	case lock <- struct{}{}:
		defer func() { <-lock }()
	case <-ctx.Done():
		return "", fmt.Errorf("failed to wait for the conversion of image %s: %w", image, ctx.Err())
	}

	dst := filepath.Join(b.imagesDir(), strings.TrimPrefix(id, "sha256:")+".ext4")
	if _, err := os.Stat(dst); err == nil {
		return dst, nil
	}

	b.log.Info().Str("image", image).Str("id", id).Msg("Converting image to rootfs")
	if err := b.convertImage(ctx, image, dst); err != nil {
		return "", err
	}
	return dst, nil
}

func imageID(ctx context.Context, image string) (string, error) {
	output, err := cli.Output(ctx, exec.CommandContext(ctx, "docker", "image", "inspect", "--format", "{{.Id}}", image), cli.ShortAnswer)
	if err != nil {
		return "", fmt.Errorf("failed to inspect image %s: %w", image, err)
	}
	return strings.TrimSpace(string(output)), nil
}

// imageLock returns the lock for converting an image. It is a channel, so that
// waiting for it can end with a context.
func (b *Backend) imageLock(id string) chan struct{} {
	b.imageMu.Lock()
	defer b.imageMu.Unlock()
	if _, ok := b.imageLocks[id]; !ok {
		b.imageLocks[id] = make(chan struct{}, 1)
	}
	return b.imageLocks[id]
}

// convertImage exports an OCI image's filesystem into an ext4 file.
func (b *Backend) convertImage(ctx context.Context, image, dst string) (err error) {
	if err := os.MkdirAll(b.imagesDir(), 0o700); err != nil {
		return fmt.Errorf("failed to create images dir: %w", err)
	}
	// Extract next to the cache rather than in /tmp, which may be a small tmpfs
	tmp, err := os.MkdirTemp(b.imagesDir(), "extract-")
	if err != nil {
		return fmt.Errorf("failed to create extract dir: %w", err)
	}
	defer func() { b.warnLeft(tmp, os.RemoveAll(tmp)) }()

	// The command is never run, it only allows images without a CMD
	output, err := cli.Output(ctx, exec.CommandContext(ctx, "docker", "create", image, "/bin/true"), cli.ShortAnswer)
	if err != nil {
		return fmt.Errorf("failed to create container from %s: %w", image, err)
	}
	cid := strings.TrimSpace(string(output))
	defer func() {
		cleanupCtx, cancel := b.cleanupContext(ctx)
		defer cancel()
		if err := run(cleanupCtx, "docker", "rm", "-f", "-v", cid); err != nil {
			b.log.Warn().Err(err).Str("container", cid).Msg("Failed to delete the container of a conversion")
		}
	}()

	if err := exportTo(ctx, cid, tmp); err != nil {
		return err
	}

	// systemd treats /.dockerenv as a sign that it runs in a container
	if err := os.Remove(filepath.Join(tmp, ".dockerenv")); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove .dockerenv: %w", err)
	}

	contentBytes, entries, err := estimateContent(tmp)
	if err != nil {
		return fmt.Errorf("failed to measure image content: %w", err)
	}
	size := imageSize(contentBytes)

	tmpImg := dst + ".tmp"
	_ = os.Remove(tmpImg) // If it is still there, OpenFile fails
	f, err := os.OpenFile(tmpImg, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("failed to create image file: %w", err)
	}
	defer func() {
		if err != nil {
			b.warnLeft(tmpImg, os.Remove(tmpImg))
		}
	}()
	if err := errors.Join(f.Truncate(size), f.Close()); err != nil {
		return fmt.Errorf("failed to size image file: %w", err)
	}

	inodes := strconv.FormatInt(inodeCount(entries, size), 10)
	if err := run(ctx, "mkfs.ext4", "-F", "-q", "-N", inodes, "-d", tmp, tmpImg); err != nil {
		return fmt.Errorf("failed to build rootfs: %w", err)
	}
	if err := os.Rename(tmpImg, dst); err != nil {
		return fmt.Errorf("failed to store rootfs: %w", err)
	}
	return nil
}

// warnLeft logs that something of a conversion could not be deleted.
func (b *Backend) warnLeft(path string, err error) {
	if err != nil && !os.IsNotExist(err) {
		b.log.Warn().Err(err).Str("path", path).Msg("Failed to delete what a conversion left, which uses disk space until you delete it")
	}
}

// exportTo streams a container's filesystem into dir.
func exportTo(ctx context.Context, cid, dir string) error {
	export := exec.CommandContext(ctx, "docker", "export", cid)
	untar := exec.CommandContext(ctx, "tar", "-x", "--numeric-owner", "-C", dir)

	pipe, err := export.StdoutPipe()
	if err != nil {
		return err
	}
	untar.Stdin = pipe

	var exportErr cli.TailBuffer
	export.Stderr = &exportErr

	if err := cli.Start(export); err != nil {
		return fmt.Errorf("failed to export container: %w", err)
	}
	if output, err := cli.CombinedOutput(ctx, untar); err != nil {
		_ = export.Process.Kill()
		_ = cli.Wait(ctx, export) // It fails, since it was killed
		return fmt.Errorf("failed to extract container: %w, output: %s", err, cli.Printable(output))
	}
	if err := cli.Wait(ctx, export); err != nil {
		return fmt.Errorf("failed to export container: %w, output: %s", err, cli.Printable(exportErr.Bytes()))
	}
	return nil
}

// growRootfs enlarges a rootfs file and its filesystem to size bytes.
func growRootfs(ctx context.Context, rootfs string, size int64) error {
	fi, err := os.Stat(rootfs)
	if err != nil {
		return fmt.Errorf("failed to stat rootfs: %w", err)
	}
	if fi.Size() >= size {
		return nil
	}
	if err := os.Truncate(rootfs, size); err != nil {
		return fmt.Errorf("failed to grow rootfs: %w", err)
	}

	output, err := cli.CombinedOutput(ctx, exec.CommandContext(ctx, "e2fsck", "-fy", rootfs))
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || !e2fsckOK(exitErr.ExitCode()) {
			return fmt.Errorf("e2fsck failed: %w, output: %s", err, cli.Printable(output))
		}
	}
	if err := run(ctx, "resize2fs", rootfs); err != nil {
		return fmt.Errorf("failed to resize rootfs: %w", err)
	}
	return nil
}

// guestFile is a file that is written into a VM's rootfs.
type guestFile struct {
	path    string
	data    string
	mode    os.FileMode
	dirMode os.FileMode
}

// cloudInitConfig makes cloud-init use the seed in the rootfs. It must leave
// eth0 alone, which the kernel has already configured, and the filesystem, which
// arvm has already grown and cloud-init fails to resize.
const cloudInitConfig = `datasource_list: [NoCloud, None]
network:
  config: disabled
resize_rootfs: false
`

// cloudInitFiles returns the files that pass user data to cloud-init as a
// NoCloud seed. The instance ID makes it run even if it already did in the image.
func cloudInitFiles(spec types.InstanceSpec) ([]guestFile, error) {
	if spec.UserData == "" {
		return nil, nil
	}
	data, err := os.ReadFile(spec.UserData)
	if err != nil {
		return nil, fmt.Errorf("failed to read user_data: %w", err)
	}
	metaData := fmt.Sprintf("instance-id: %s\nlocal-hostname: %s\n", spec.Name, spec.Name)
	return []guestFile{
		{"etc/cloud/cloud.cfg.d/99-arvm.cfg", cloudInitConfig, 0o644, 0o755},
		{"var/lib/cloud/seed/nocloud/meta-data", metaData, 0o644, 0o755},
		{"var/lib/cloud/seed/nocloud/user-data", string(data), 0o600, 0o755},
	}, nil
}

// injectFiles writes the SSH key, network identity and user data into the rootfs.
func (b *Backend) injectFiles(ctx context.Context, dir, rootfs string, spec types.InstanceSpec) (err error) {
	pub, err := os.ReadFile(b.keyPath() + ".pub")
	if err != nil {
		return fmt.Errorf("failed to read ssh public key: %w", err)
	}
	userData, err := cloudInitFiles(spec)
	if err != nil {
		return err
	}

	mnt := mountPoint(dir)
	if err := os.Mkdir(mnt, 0o700); err != nil {
		return fmt.Errorf("failed to create mount point: %w", err)
	}
	// Remove only the empty mount point, never the guest's files
	defer func() { _ = os.Remove(mnt) }()

	umount := func() error {
		cleanupCtx, cancel := b.cleanupContext(ctx)
		defer cancel()
		return run(cleanupCtx, "umount", mnt)
	}
	if err := run(ctx, "mount", "-o", "loop", rootfs, mnt); err != nil {
		if ctx.Err() != nil {
			_ = umount() // It may have been mounted just before the command was stopped
		}
		return fmt.Errorf("failed to mount rootfs: %w", err)
	}
	defer func() {
		// The VM must not use a disk that the host still writes to
		if umountErr := umount(); umountErr != nil && err == nil {
			err = fmt.Errorf("failed to unmount rootfs: %w", umountErr)
		}
	}()

	files := append([]guestFile{
		{"root/.ssh/authorized_keys", string(pub), 0o600, 0o700},
		{"etc/resolv.conf", "nameserver " + b.nameserver + "\n", 0o644, 0o755},
		{"etc/hostname", spec.Name + "\n", 0o644, 0o755},
		{"etc/hosts", "127.0.0.1 localhost " + spec.Name + "\n", 0o644, 0o755},
	}, userData...)
	for _, f := range files {
		if err := writeGuestFile(mnt, f.path, []byte(f.data), f.mode, f.dirMode); err != nil {
			return fmt.Errorf("failed to write /%s: %w", f.path, err)
		}
	}
	return nil
}

// writeGuestFile writes a file under root without following symlinks out of
// it. Symlinked parent directories are refused, and a symlink at the target
// is replaced by a regular file.
func writeGuestFile(root, path string, data []byte, mode, dirMode os.FileMode) error {
	parts := strings.Split(strings.Trim(filepath.Clean("/"+path), "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		return fmt.Errorf("invalid path: %s", path)
	}

	cur := root
	for _, part := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		switch {
		case os.IsNotExist(err):
			if err := os.Mkdir(cur, dirMode); err != nil {
				return err
			}
			if err := os.Chmod(cur, dirMode); err != nil {
				return err
			}
		case err != nil:
			return err
		case fi.Mode()&os.ModeSymlink != 0:
			return fmt.Errorf("refusing to follow symlink: %s", cur)
		case !fi.IsDir():
			return fmt.Errorf("not a directory: %s", cur)
		}
	}

	target := filepath.Join(cur, parts[len(parts)-1])
	if fi, err := os.Lstat(target); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove(target); err != nil {
			return err
		}
	}
	if err := os.WriteFile(target, data, mode); err != nil {
		return err
	}
	return os.Chmod(target, mode)
}

// setupTap creates the VM's TAP device with the host side address.
func setupTap(ctx context.Context, m *meta) error {
	steps := [][]string{
		{"tuntap", "add", "dev", m.Tap, "mode", "tap"},
		{"addr", "add", m.HostIP + "/30", "dev", m.Tap},
		{"link", "set", m.Tap, "up"},
	}
	for _, args := range steps {
		if err := run(ctx, "ip", args...); err != nil {
			return fmt.Errorf("failed to set up tap device: %w", err)
		}
	}
	return nil
}

// deleteTap removes a TAP device, treating a missing device as success.
func deleteTap(ctx context.Context, tap string) error {
	output, err := cli.CombinedOutput(ctx, exec.CommandContext(ctx, "ip", "link", "del", tap))
	if err != nil && !strings.Contains(string(output), "Cannot find device") && !strings.Contains(string(output), "does not exist") {
		return fmt.Errorf("failed to delete tap device: %w, output: %s", err, cli.Printable(output))
	}
	return nil
}

type vmBootSource struct {
	KernelImagePath string `json:"kernel_image_path"`
	BootArgs        string `json:"boot_args"`
}

type vmDrive struct {
	DriveID      string         `json:"drive_id"`
	PathOnHost   string         `json:"path_on_host"`
	IsRootDevice bool           `json:"is_root_device"`
	IsReadOnly   bool           `json:"is_read_only"`
	RateLimiter  *vmRateLimiter `json:"rate_limiter,omitempty"`
}

// vmRateLimiter limits a drive, or one direction of a network interface.
type vmRateLimiter struct {
	Bandwidth vmTokenBucket `json:"bandwidth"`
}

// vmTokenBucket has the bytes that can be used at once, and the time in milliseconds
// after which an empty bucket is full again.
type vmTokenBucket struct {
	Size       int64 `json:"size"`
	RefillTime int64 `json:"refill_time"`
}

// rateLimiter returns a limiter for a number of bytes per second, or nil without a
// limit. After a pause, two buckets can be used at once, since Firecracker only fills an
// empty one when it is needed, with all the time since the last time. It lets a request
// that is larger than the bucket pass and then waits.
func rateLimiter(bytesPerSecond int64) *vmRateLimiter {
	if bytesPerSecond <= 0 {
		return nil
	}
	return &vmRateLimiter{vmTokenBucket{Size: bytesPerSecond, RefillTime: 1000}}
}

type vmMachineConfig struct {
	VCPUCount  int `json:"vcpu_count"`
	MemSizeMiB int `json:"mem_size_mib"`
}

type vmNetworkInterface struct {
	IfaceID       string         `json:"iface_id"`
	GuestMAC      string         `json:"guest_mac"`
	HostDevName   string         `json:"host_dev_name"`
	RxRateLimiter *vmRateLimiter `json:"rx_rate_limiter,omitempty"`
	TxRateLimiter *vmRateLimiter `json:"tx_rate_limiter,omitempty"`
}

type vmFile struct {
	BootSource        vmBootSource         `json:"boot-source"`
	Drives            []vmDrive            `json:"drives"`
	MachineConfig     vmMachineConfig      `json:"machine-config"`
	NetworkInterfaces []vmNetworkInterface `json:"network-interfaces"`
}

// vmConfig builds the Firecracker --config-file JSON for an instance.
func (b *Backend) vmConfig(spec types.InstanceSpec, m *meta) ([]byte, error) {
	name, cpus, memoryMB := spec.Name, spec.CPUs, spec.MemoryMB
	if cpus <= 0 {
		cpus = 1
	}
	if memoryMB <= 0 {
		memoryMB = defaultMemoryMB
	}
	guest := net.ParseIP(m.GuestIP)
	if guest == nil {
		return nil, fmt.Errorf("invalid guest ip: %s", m.GuestIP)
	}

	// The kernel configures eth0 from the ip= argument
	ipArg := fmt.Sprintf("ip=%s::%s:255.255.255.252:%s:eth0:off", m.GuestIP, m.HostIP, name)
	network := rateLimiter(int64(spec.NetworkMbitPerSecond) * 1_000_000 / 8)
	return json.MarshalIndent(vmFile{
		BootSource: vmBootSource{
			KernelImagePath: b.kernel,
			BootArgs:        b.bootArgs + " " + ipArg,
		},
		Drives: []vmDrive{{
			DriveID:      "rootfs",
			PathOnHost:   filepath.Join(b.instanceDir(name), "rootfs.ext4"),
			IsRootDevice: true,
			RateLimiter:  rateLimiter(int64(spec.DiskMBPerSecond) * 1_000_000),
		}},
		MachineConfig: vmMachineConfig{VCPUCount: cpus, MemSizeMiB: memoryMB},
		NetworkInterfaces: []vmNetworkInterface{{
			IfaceID:       "eth0",
			GuestMAC:      macFor(guest),
			HostDevName:   m.Tap,
			RxRateLimiter: network,
			TxRateLimiter: network,
		}},
	}, "", "  ")
}

// launch starts firecracker for an instance, detached from the request.
func (b *Backend) launch(dir string, m *meta) error {
	logFile, err := os.OpenFile(filepath.Join(dir, "console.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("failed to open console log: %w", err)
	}

	cmd := exec.Command(b.binary, "--config-file", filepath.Join(dir, "vm.json"), "--no-api")
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	err = cmd.Start()
	_ = logFile.Close() // The process has its own copy
	if err != nil {
		return fmt.Errorf("failed to start firecracker: %w", err)
	}

	m.PID = cmd.Process.Pid
	m.StartedAt = time.Now()
	if err := writeMeta(dir, m); err != nil {
		// Nothing could find the process later. SIGKILL cannot be ignored
		if killErr := cmd.Process.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
			go func() { _ = cmd.Wait() }()
			return errors.Join(err, fmt.Errorf("failed to stop firecracker, process %d still runs: %w", m.PID, killErr))
		}
		_ = cmd.Wait()
		return err
	}

	// Reap the process when it exits
	go func() { _ = cmd.Wait() }()
	return nil
}

// Maintain keeps the console logs of all instances from filling the host's
// disk, until ctx ends. The jobs can write to them without a limit.
func (b *Backend) Maintain(ctx context.Context) {
	b.maintain(ctx, consoleLogLimit, consoleLogInterval)
}

func (b *Backend) maintain(ctx context.Context, limit int64, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		b.limitConsoleLogs(limit)

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// limitConsoleLogs empties every console log that is larger than limit. It
// looks for the instances on disk, since some can be from before a restart.
func (b *Backend) limitConsoleLogs(limit int64) {
	entries, err := os.ReadDir(b.instancesDir())
	if err != nil && !os.IsNotExist(err) {
		b.log.Error().Err(err).Msg("Failed to list instances to limit their console logs")
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		// An instance has no log before it is launched and once it is removed
		if err := limitFile(filepath.Join(b.instancesDir(), e.Name(), "console.log"), limit); err != nil && !os.IsNotExist(err) {
			b.log.Error().Err(err).Str("name", e.Name()).Msg("Failed to limit the console log")
		}
	}
}

// limitFile empties a file that is larger than limit. A process that has it
// open for appending goes on at its start.
func limitFile(path string, limit int64) error {
	fi, err := os.Stat(path)
	if err != nil || fi.Size() <= limit {
		return err
	}
	return os.Truncate(path, 0)
}

func (b *Backend) Get(ctx context.Context, id string) (*types.Instance, error) {
	dir := b.instanceDir(id)
	m, err := readMeta(dir)
	if err != nil {
		if os.IsNotExist(err) {
			// Without its meta.json, an instance is only partly removed
			if _, statErr := os.Lstat(dir); !os.IsNotExist(statErr) {
				return nil, err
			}
			return nil, fmt.Errorf("%w: %s", types.ErrInstanceNotFound, id)
		}
		return nil, err
	}

	status := types.StatusStopped
	if alive(m.PID, filepath.Join(dir, "vm.json")) {
		status = types.StatusRunning
	}

	return &types.Instance{
		ID:         id,
		Name:       id,
		Status:     status,
		IPAddress:  m.GuestIP,
		CreatedAt:  m.CreatedAt,
		StartedAt:  m.StartedAt,
		BackendRef: id,
	}, nil
}

// List looks for VMs on disk. It leaves out those whose meta.json cannot be read, and names
// them in the error.
func (b *Backend) List(ctx context.Context) ([]types.ListedInstance, error) {
	entries, err := os.ReadDir(b.instancesDir())
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("failed to list instances: %w", err)
	}
	var instances []types.ListedInstance
	var errs []error
	for _, e := range entries {
		// Delete refuses other names
		if !e.IsDir() || !validName(e.Name()) {
			continue
		}
		instance, err := b.listed(e.Name())
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to read meta for %s: %w", e.Name(), err))
		} else if instance != nil {
			instances = append(instances, *instance)
		}
	}
	return instances, errors.Join(errs...)
}

// listed returns the entry of List for a VM. It is nil if the VM is gone.
func (b *Backend) listed(name string) (*types.ListedInstance, error) {
	m, err := readMeta(b.instanceDir(name))
	if os.IsNotExist(err) {
		if _, statErr := os.Lstat(b.instanceDir(name)); os.IsNotExist(statErr) {
			return nil, nil
		}
		// Without its meta.json, an instance is only partly removed
		return &types.ListedInstance{ID: name, Name: name}, nil
	}
	if err != nil {
		return nil, err
	}
	return &types.ListedInstance{ID: name, Name: name, Mark: m.Server, CreatedAt: m.CreatedAt}, nil
}

func (b *Backend) Delete(ctx context.Context, id string, force bool) error {
	b.log.Info().Str("name", id).Bool("force", force).Msg("Deleting Firecracker VM")

	// The name becomes a path whose files are removed
	if !validName(id) {
		return fmt.Errorf("invalid instance name: %q", id)
	}
	m, err := readMeta(b.instanceDir(id))
	if os.IsNotExist(err) {
		// An interrupted removal can leave the other files behind
		if _, statErr := os.Lstat(b.instanceDir(id)); statErr == nil && force {
			return b.remove(ctx, id, nil)
		}
		return fmt.Errorf("%w: %s", types.ErrInstanceNotFound, id)
	}
	if err != nil {
		return err
	}
	if !force && alive(m.PID, filepath.Join(b.instanceDir(id), "vm.json")) {
		return fmt.Errorf("instance is running: %s", id)
	}
	return b.remove(ctx, id, m)
}

// remove kills an instance's VM and deletes its TAP device and files. m is nil if they are
// gone. After a failed creation, meta.json can be damaged or lack the process, so remove
// does not read it.
func (b *Backend) remove(ctx context.Context, id string, m *meta) error {
	dir := b.instanceDir(id)
	if m != nil {
		if err := b.kill(ctx, m.PID, filepath.Join(dir, "vm.json")); err != nil {
			// The next deletion needs the process
			return errors.Join(err, writeMeta(dir, m))
		}
		if err := deleteTap(ctx, m.Tap); err != nil {
			return err
		}
	}
	if err := b.unmount(ctx, mountPoint(dir)); err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("failed to remove instance: %w", err)
	}
	return nil
}

// unmount removes the mount point that a creation leaves behind if it cannot
// unmount the VM's disk. It fails while something is mounted there, so that no
// files are deleted through the mount.
func (b *Backend) unmount(ctx context.Context, mnt string) error {
	// A directory with a mount cannot be removed
	if err := os.Remove(mnt); err == nil || os.IsNotExist(err) {
		return nil
	}
	umountCtx, cancel := context.WithTimeout(ctx, b.cleanupLimit/2)
	defer cancel()
	if err := run(umountCtx, "umount", mnt); err != nil {
		b.log.Warn().Err(err).Str("path", mnt).Msg("Failed to unmount a disk, detaching it instead")
		if err := run(ctx, "umount", "-l", mnt); err != nil {
			return fmt.Errorf("failed to detach rootfs: %w", err)
		}
	}
	if err := os.Remove(mnt); err != nil {
		return fmt.Errorf("failed to remove mount point: %w", err)
	}
	return nil
}

// kill sends SIGKILL to a VM's process if it is still that VM, then waits
// briefly for it to exit. It returns an error if the process still runs.
func (b *Backend) kill(ctx context.Context, pid int, vmJSON string) error {
	if !alive(pid, vmJSON) {
		return nil
	}
	err := sendKill(pid)
	if waitGone(ctx, pid, vmJSON, 5*time.Second) {
		return nil
	}
	if err == nil {
		err = errors.New("it still runs")
	}
	return fmt.Errorf("failed to kill the VM's process %d: %w", pid, err)
}

// waitGone polls until the VM's process exits or the timeout passes.
func waitGone(ctx context.Context, pid int, vmJSON string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !alive(pid, vmJSON) {
			return true
		}
		select {
		case <-ctx.Done():
			return !alive(pid, vmJSON)
		case <-time.After(200 * time.Millisecond):
		}
	}
	return !alive(pid, vmJSON)
}

func (b *Backend) Start(ctx context.Context, id string) error {
	dir := b.instanceDir(id)
	m, err := readMeta(dir)
	if err != nil {
		return fmt.Errorf("failed to read instance: %w", err)
	}
	if alive(m.PID, filepath.Join(dir, "vm.json")) {
		return nil
	}

	// TAP devices do not survive a host reboot
	if run(ctx, "ip", "link", "show", m.Tap) != nil {
		if err := setupTap(ctx, m); err != nil {
			return err
		}
	}
	return b.launch(dir, m)
}

func (b *Backend) Stop(ctx context.Context, id string, force bool) error {
	dir := b.instanceDir(id)
	vmJSON := filepath.Join(dir, "vm.json")
	m, err := readMeta(dir)
	if err != nil {
		return fmt.Errorf("failed to read instance: %w", err)
	}
	if !alive(m.PID, vmJSON) {
		return nil
	}

	if !force {
		// With reboot=k firecracker exits when the guest reboots. The
		// connection drops during the reboot, so the result is ignored.
		rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, _ = b.Exec(rctx, id, []string{"reboot"}, nil)
		cancel()
		if waitGone(ctx, m.PID, vmJSON, 30*time.Second) {
			return nil
		}
	}

	return b.kill(ctx, m.PID, vmJSON)
}

func (b *Backend) Exec(ctx context.Context, id string, cmdArgs []string, stdin io.Reader) (*types.ExecResult, error) {
	m, err := readMeta(b.instanceDir(id))
	if err != nil {
		return nil, fmt.Errorf("failed to read instance: %w", err)
	}

	cmd := exec.CommandContext(ctx, "ssh", sshArgs(b.keyPath(), m.GuestIP, cmdArgs)...)
	return cli.Run(ctx, cmd, stdin)
}

// Command returns the ssh command that runs another one for a person.
func (b *Backend) Command(id string, cmdArgs []string, terminal bool) ([]string, error) {
	m, err := readMeta(b.instanceDir(id))
	if err != nil {
		return nil, fmt.Errorf("failed to read instance: %w", err)
	}
	// Without this key, ssh would try those of the person
	key, err := os.Open(b.keyPath())
	if err != nil {
		return nil, fmt.Errorf("failed to read the key for the VM: %w", err)
	}
	_ = key.Close()
	args := []string{"ssh"}
	if terminal {
		args = append(args, "-t")
	}
	return append(args, sshArgs(b.keyPath(), m.GuestIP, cmdArgs)...), nil
}

func (b *Backend) WaitForReady(ctx context.Context, id string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		instance, err := b.Get(ctx, id)
		if err == nil && instance.Status == types.StatusRunning {
			result, err := b.Exec(ctx, id, []string{"true"}, nil)
			if err == nil && result.ExitCode == 0 {
				return nil
			}
		}

		time.Sleep(time.Second)
	}

	return fmt.Errorf("timeout waiting for VM to be ready")
}

func (b *Backend) GetLogs(ctx context.Context, id string, since time.Time) (io.ReadCloser, error) {
	f, err := os.Open(filepath.Join(b.instanceDir(id), "console.log"))
	if err != nil {
		return nil, fmt.Errorf("failed to open console log: %w", err)
	}
	return f, nil
}

// validName reports whether an instance name is safe to use as a directory,
// hostname and kernel argument.
func validName(name string) bool {
	return naming.ValidInstanceName(types.BackendFirecracker, name)
}

// isImagePath reports whether an image refers to an ext4 file on the host
// rather than an OCI image.
func isImagePath(image string) bool {
	return filepath.IsAbs(image) || strings.HasSuffix(image, ".ext4")
}

// allocateIndex returns the lowest index not in used.
func allocateIndex(used []int) int {
	taken := make(map[int]bool, len(used))
	for _, i := range used {
		taken[i] = true
	}
	i := 0
	for taken[i] {
		i++
	}
	return i
}

// addressesFor returns the host and guest addresses of the /30 at index.
func addressesFor(subnet *net.IPNet, index int) (net.IP, net.IP, error) {
	base := subnet.IP.Mask(subnet.Mask).To4()
	if base == nil {
		return nil, nil, fmt.Errorf("subnet must be IPv4: %s", subnet)
	}
	ones, bits := subnet.Mask.Size()
	size := int64(1) << uint(bits-ones)
	offset := int64(index) * 4
	if index < 0 || offset+4 > size {
		return nil, nil, fmt.Errorf("subnet %s has no room for instance %d", subnet, index)
	}

	start := uint32(base[0])<<24 | uint32(base[1])<<16 | uint32(base[2])<<8 | uint32(base[3])
	ip := func(n uint32) net.IP {
		return net.IPv4(byte(n>>24), byte(n>>16), byte(n>>8), byte(n)).To4()
	}
	return ip(start + uint32(offset) + 1), ip(start + uint32(offset) + 2), nil
}

// macFor derives a locally administered MAC address from an IPv4 address.
func macFor(ip net.IP) string {
	v4 := ip.To4()
	return fmt.Sprintf("06:00:%02x:%02x:%02x:%02x", v4[0], v4[1], v4[2], v4[3])
}

// shellQuote quotes a string for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// sshArgs builds the ssh arguments to run a command in a VM. SSH joins the
// remote command into one shell string, so each argument is quoted. It uses
// neither configuration, known hosts nor other keys of the host and the user: a job can have
// root in the VM, and must not get an agent, variables or a way to another network.
func sshArgs(key, ip string, cmd []string) []string {
	quoted := make([]string, len(cmd))
	for i, arg := range cmd {
		quoted[i] = shellQuote(arg)
	}
	return []string{
		"-F", "/dev/null",
		"-o", "IdentitiesOnly=yes",
		"-i", key,
		"-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=/dev/null",
		"-o", "GlobalKnownHostsFile=/dev/null",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=5",
		"-o", "LogLevel=ERROR",
		sshUser + "@" + ip,
		"--",
		strings.Join(quoted, " "),
	}
}

// targetSize returns the disk size in bytes for a pool's disk_gb.
func targetSize(diskGB int) int64 {
	if diskGB <= 0 {
		diskGB = defaultDiskGB
	}
	return int64(diskGB) * gib
}

// imageSize returns the size in bytes of an image built from content bytes.
func imageSize(contentBytes int64) int64 {
	size := contentBytes + contentBytes/4
	if size < gib {
		return gib
	}
	return size
}

// inodeCount returns the inode count for an image, never fewer than the
// default of one inode per 16 KiB, since resize2fs keeps the density.
func inodeCount(entries, size int64) int64 {
	n := entries + entries/4 + 1024
	if d := size / 16384; d > n {
		return d
	}
	return n
}

// estimateContent returns the space a directory tree needs in ext4 blocks and
// its number of entries, not counting the root itself.
func estimateContent(dir string) (int64, int64, error) {
	var total, entries int64
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == dir {
			return nil
		}
		entries++
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case info.Mode().IsRegular():
			total += (info.Size() + blockSize - 1) / blockSize * blockSize
		case info.IsDir(), info.Mode()&os.ModeSymlink != 0:
			total += blockSize
		}
		return nil
	})
	return total, entries, err
}

// e2fsckOK reports whether an e2fsck exit code means the filesystem is usable.
// Codes are bit flags: 1 errors corrected, 2 reboot advised.
func e2fsckOK(code int) bool {
	return code >= 0 && code < 4
}

// These can be replaced in tests, so that no signal reaches another process.
var (
	sendKill    = func(pid int) error { return syscall.Kill(pid, syscall.SIGKILL) }
	readCmdline = func(pid int) ([]byte, error) { return os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid)) }
)

// alive reports whether pid is the firecracker process for vmJSON.
func alive(pid int, vmJSON string) bool {
	if pid <= 0 {
		return false
	}
	cmdline, err := readCmdline(pid)
	if err != nil {
		return false
	}
	return cmdlineMatches(cmdline, vmJSON)
}

// cmdlineMatches reports whether a NUL separated command line passes vmJSON
// to --config-file.
func cmdlineMatches(cmdline []byte, vmJSON string) bool {
	args := strings.Split(string(cmdline), "\x00")
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--config-file" && args[i+1] == vmJSON {
			return true
		}
	}
	return false
}

func parseMeta(data []byte) (*meta, error) {
	var m meta
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func readMeta(dir string) (*meta, error) {
	data, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return nil, err
	}
	return parseMeta(data)
}

// writeMeta replaces meta.json atomically so readers never see a partial file.
func writeMeta(dir string, m *meta) (err error) {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".meta-*.json")
	if err != nil {
		return fmt.Errorf("failed to write meta: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.Remove(f.Name()) // Otherwise it is deleted with the instance
		}
	}()
	_, err = f.Write(data)
	if err := errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("failed to write meta: %w", err)
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, "meta.json")); err != nil {
		return fmt.Errorf("failed to write meta: %w", err)
	}
	return nil
}
