# actions-runner-vm

A GitHub Actions runner orchestrator for non-Kubernetes environments. Similar to Actions Runner Controller (ARC), but designed to work with VM and container backends like Orbstack, Incus, and LXD.

## Features

- **Multiple Backends**: Support for Orbstack machines, Incus VMs, Incus containers, LXD clusters, Docker, and Firecracker microVMs
- **GitHub App Authentication**: Secure authentication using GitHub Apps
- **Scale Set API**: Long-polling for job acquisition (like ARC), with one runner scale set per distinct set of pool labels
- **Pool-based Configuration**: Define runner pools with specific backends, labels, and resource limits
- **HTTP API**: RESTful API for monitoring and management
- **CLI Tools**: `arvm` daemon and `arvmctl` management CLI
- **Prometheus Metrics**: Built-in metrics for monitoring
- **SQLite Persistence**: Lightweight state storage

## Installation

### From Source

```bash
# Clone the repository
git clone https://github.com/josegonzalez/actions-runner-vm.git
cd actions-runner-vm

# Build
make build

# Binaries are in ./bin/
./bin/arvm --help
./bin/arvmctl --help
```

### Requirements

- Go 1.27.3 or later
- One of the supported backends:
  - [Orbstack](https://orbstack.dev/) (macOS)
  - [Incus](https://linuxcontainers.org/incus/) (Linux)
  - [LXD](https://canonical.com/lxd) (Linux)
  - [Firecracker](https://firecracker-microvm.github.io/) (Linux with KVM)

### ARM hosts (e.g. Raspberry Pi 4)

The runner build matching each instance's architecture (x64, arm64, or arm) is downloaded automatically. On arm64 hosts:

- Use `arm64` instead of `x64` in pool labels and `runs-on`
- `incus-container` is the lightest option; `incus-vm` and `lxd` require KVM, which needs a 64-bit kernel
- `go-sqlite3` requires CGO, so build on the host itself or cross-compile with an aarch64 C toolchain (e.g. `GOOS=linux GOARCH=arm64 CGO_ENABLED=1 CC=aarch64-linux-gnu-gcc make build`)

## Quick Start

### 1. Create a GitHub App

1. Go to your organization/user settings → Developer settings → GitHub Apps
2. Create a new GitHub App with these permissions:
   - **Repository permissions**:
     - Actions: Read and write
     - Administration: Read and write
     - Metadata: Read-only
   - **Organization permissions** (if using org-level runners):
     - Self-hosted runners: Read and write
3. Generate and download a private key
4. Install the app on your organization/repository
5. Note the App ID and Installation ID

### 2. Create Configuration

```yaml
# config.yaml
global:
  log_level: info
  data_dir: /var/lib/arvm
  max_concurrent_runners: 50

github:
  app_id: 123456
  installation_id: 78901234
  private_key_path: /path/to/private-key.pem
  scope:
    type: organization  # or "repository"
    name: my-org        # org name or owner/repo

backends:
  - name: orbstack-local
    type: orbstack

pools:
  - name: linux-runners
    backend: orbstack-local
    labels:
      - self-hosted
      - linux
      - x64
    instance:
      image: ubuntu:22.04
      cpus: 4
      memory_mb: 8192
      disk_gb: 50
    max_runners: 10
    ephemeral: true

api:
  listen: 127.0.0.1:8443
  auth:
    mode: optional  # none | optional | required

database:
  path: /var/lib/arvm/state.db
```

### 3. Start the Server

```bash
arvm serve --config config.yaml
```

### 4. Use in Your Workflows

```yaml
# .github/workflows/example.yml
jobs:
  build:
    runs-on: [self-hosted, linux, x64]
    steps:
      - uses: actions/checkout@v4
      - run: echo "Running on arvm!"
```

## Configuration Reference

### Global Settings

| Field | Description | Default |
|-------|-------------|---------|
| `log_level` | Logging level (trace, debug, info, warn, error) | `info` |
| `data_dir` | Directory for data storage | `/var/lib/arvm` |
| `max_concurrent_runners` | Maximum active runners across all pools | `50` |
| `dispatch_concurrency` | Number of runners provisioned concurrently | `50` |
| `runner_version` | GitHub Actions runner version to install | Pinned per release |

### GitHub Settings

| Field | Description | Required |
|-------|-------------|----------|
| `app_id` | GitHub App ID | Yes |
| `installation_id` | GitHub App Installation ID | Yes |
| `private_key_path` | Path to private key PEM file | Yes* |
| `private_key` | Private key content (alternative) | Yes* |
| `scope.type` | `organization` or `repository` | Yes |
| `scope.name` | Organization name or `owner/repo` | Yes |
| `api_url` | GitHub API URL (for GHES) | No |
| `scale_set_prefix` | Start of scale set names, `arvm` by default. Must differ between arvm instances that share a scope | No |

### Backend Types

| Type | Description |
|------|-------------|
| `orbstack` | Orbstack Linux machines (macOS) |
| `incus-vm` | Incus virtual machines |
| `incus-container` | Incus system containers |
| `lxd` | LXD virtual machines |
| `docker` | Docker containers using a nesting runtime such as Sysbox |
| `firecracker` | Firecracker microVMs on the local host |

### Pool Settings

| Field | Description | Default |
|-------|-------------|---------|
| `name` | Pool name (unique) | Required |
| `backend` | Backend name to use | Required |
| `labels` | Runner labels for matching | Required |
| `instance.image` | OS image to use | Required |
| `instance.arch` | Instance architecture (Orbstack only, ignored by firecracker) | `amd64` |
| `instance.cpus` | Number of CPUs | Backend default |
| `instance.memory_mb` | Memory in MB | Backend default |
| `instance.disk_gb` | Disk size in GB | Backend default (`10` for firecracker) |
| `instance.nested` | Enable nested containers (incus-container, firecracker) | `false` |
| `max_runners` | Maximum runners in pool | `10` |
| `min_runners` | Runners kept waiting for jobs, within `max_runners` | `0` |
| `ephemeral` | Runners are always deleted after one job, arvm logs a warning unless this is `true` | `false` |

### API Authentication Modes

| Mode | Description |
|------|-------------|
| `none` | No authentication (binds to localhost only) |
| `optional` | Accept authenticated and unauthenticated requests |
| `required` | Require Bearer token for all requests |

### Multiple hosts

A single arvm instance can manage Incus containers on several hosts, such as a group of Raspberry Pis.

**Separate Incus servers.** Add each host as a remote on the machine running arvm, then define one backend and one pool per host with the same labels:

```bash
incus remote add pi1 https://pi1:8443
incus remote add pi2 https://pi2:8443
```

```yaml
backends:
  - name: pi1
    type: incus-container
    remote: pi1
  - name: pi2
    type: incus-container
    remote: pi2

pools:
  - name: pi1-runners
    backend: pi1
    labels: [self-hosted, linux, arm64]
    instance:
      image: images:ubuntu/22.04
    max_runners: 2
    ephemeral: true
  - name: pi2-runners
    backend: pi2
    labels: [self-hosted, linux, arm64]
    instance:
      image: images:ubuntu/22.04
    max_runners: 2
    ephemeral: true
```

When several enabled pools have the same labels, a job goes to the pool with the most free capacity, so jobs are spread across hosts and spill over when one is full. Each pool's `max_runners` is the limit for that host.

**Incus cluster.** Alternatively, join the hosts into an [Incus cluster](https://linuxcontainers.org/incus/docs/main/explanation/clustering/) and use a single backend whose `remote` points at the cluster (or no `remote` when arvm runs on a cluster member). Incus decides which member each container is placed on, and the pool's `max_runners` covers the whole cluster. A highly available cluster database needs at least three members.

### Startup

arvm waits up to five minutes for an instance to be ready before it installs the runner. Incus and LXD instances that run systemd are ready once `systemctl is-system-running` reports `running` or `degraded`, so services that are slow to start in an image delay its runners. Other instances are ready as soon as they can run commands.

### Nested containers

Workflows that run `docker` commands, service containers, or `container:` jobs need nested containers inside the runner.

**Incus containers.** Set `nested: true` on the pool. arvm enables `security.nesting` and syscall interception for `mknod` and `setxattr` on the container, and installs Docker inside it if the image does not already include it. Other Incus instance options can be passed through the backend's `settings`, which are applied as `-c key=value`.

```yaml
pools:
  - name: pi1-runners
    backend: pi1
    labels: [self-hosted, linux, arm64]
    instance:
      image: images:ubuntu/22.04
      nested: true
```

**Docker with Sysbox.** The `docker` backend runs each runner as a container using the [Sysbox](https://github.com/nestybox/sysbox) runtime, which can run its own Docker daemon without `--privileged`. Set `remote` to a Docker host such as `ssh://pi@pi1` (empty uses the local daemon), and optionally `settings.runtime` (default `sysbox-runc`). Sysbox must be installed on each Docker host. The image must ship an init, Docker, and `bash`, `curl` and `tar`, for example Nestybox's `systemd-docker` images or one built on them. `instance.disk_gb` is ignored by this backend.

```yaml
backends:
  - name: pi1-docker
    type: docker
    remote: ssh://pi@pi1

pools:
  - name: pi1-docker-runners
    backend: pi1-docker
    labels: [self-hosted, linux, arm64]
    instance:
      image: nestybox/ubuntu-jammy-systemd-docker
      memory_mb: 2048
```

Ubuntu 25.04 and later only allow FUSE mounts in a few directories, so containers fail to start with `failed to pre-register with sysbox-fs`. Install `fuse3`, allow the directory Sysbox uses in `/etc/apparmor.d/local/fusermount3`, and load the change with `sudo apparmor_parser -r /etc/apparmor.d/fusermount3`:

```text
mount fstype=@{fuse_types} options=(nosuid,nodev) options in (ro,rw) -> /var/lib/sysboxfs/**/,
umount /var/lib/sysboxfs/**/,
```

**Kata Containers.** The `docker` backend can also run each runner in its own VM through [Kata Containers](https://katacontainers.io/), which suits hosts that already run Docker and have KVM. Install a [Kata release](https://github.com/kata-containers/kata-containers/releases), make its `containerd-shim-kata-v2` available in `PATH`, for example as a link in `/usr/local/bin`, and register it in `/etc/docker/daemon.json`:

```json
{
  "runtimes": {
    "kata": { "runtimeType": "io.containerd.kata.v2" }
  }
}
```

```yaml
backends:
  - name: kata
    type: docker
    settings:
      runtime: kata
```

Use Kata's default QEMU configuration. Docker 26 and later connect a container to its network after its VM has started, and Firecracker can't add network devices to a running VM, so containers have no network with Kata's Firecracker configuration. To run runners in Firecracker microVMs, use the [`firecracker` backend](#firecracker).

The image must keep running on its own, since the container is started without an init (an entrypoint such as `sleep infinity` works), and must include `bash`, `curl` and `tar`. The container is ready as soon as it runs, unless the image includes Docker, in which case arvm waits for the inner daemon. With `nested: true` Docker is installed but its daemon is not started, so nested containers are not supported with Kata.

**Raspberry Pi notes.** A 64-bit OS is required. Recent Raspberry Pi OS kernels on the Pi 5 may use 16K memory pages, which some container images do not support; setting `kernel=kernel8.img` in `config.txt` switches to a 4K page kernel.

### Firecracker

The `firecracker` backend runs each runner as a [Firecracker](https://firecracker-microvm.github.io/) microVM on the host running arvm. arvm prepares a root filesystem per VM, gives it a TAP device and an address from a private subnet, boots it with `firecracker --config-file`, and runs commands in it over SSH with a key it generates. Remote hosts are not supported, and only one firecracker backend can be configured per host. Several pools can share it.

**Host requirements.** Linux with `/dev/kvm`, arvm running as root, the `firecracker` binary, a guest kernel, e2fsprogs (`mkfs.ext4`, `e2fsck`, `resize2fs`), iproute2, iptables and the OpenSSH client. Docker is needed only for OCI images. The [jailer](https://github.com/firecracker-microvm/firecracker/blob/main/docs/jailer.md) is not used.

The guest kernel is an uncompressed `vmlinux` on x86_64 and a PE `Image` on aarch64. It must be built with `CONFIG_IP_PNP`, since the guest's network is configured with the kernel `ip=` argument. Nested Docker also needs overlay, bridge, netfilter and cgroup support. The kernels from Firecracker's [getting started guide](https://github.com/firecracker-microvm/firecracker/blob/main/docs/getting-started.md) work.

```yaml
backends:
  - name: firecracker-local
    type: firecracker
    settings:
      kernel: /var/lib/arvm/vmlinux

pools:
  - name: fc-runners
    backend: firecracker-local
    labels: [self-hosted, linux, x64]
    instance:
      image: /var/lib/arvm/rootfs.ext4
      cpus: 2
      memory_mb: 4096
      disk_gb: 20
    max_runners: 4
    ephemeral: true
```

| Setting | Description | Default |
|---------|-------------|---------|
| `kernel` | Path to the guest kernel | Required |
| `firecracker` | Path to the firecracker binary | `firecracker` |
| `boot_args` | Kernel arguments, `ip=` is appended | `console=ttyS0 reboot=k panic=1 pci=off` |
| `subnet` | IPv4 subnet split into one /30 per VM | `172.16.0.0/16` |
| `nameserver` | DNS server written to the guest's `/etc/resolv.conf` | `1.1.1.1` |
| `nat` | Enable IP forwarding and NAT for `subnet` | `true` |
| `data_dir` | Keys, image cache and instance files | `<global.data_dir>/firecracker` |

On aarch64, `keep_bootcon` may be added to `boot_args`.

**Images.** `instance.image` is either a path to an ext4 root filesystem (an absolute path or a name ending in `.ext4`) or an OCI image. Each VM gets a copy of the filesystem that is grown to `instance.disk_gb` (default 10) and deleted with the VM. OCI images are taken from the local Docker image store, pulled if missing, exported to an ext4 file and cached under `data_dir/images`. Firecracker's quickstart root filesystems are squashfs images and need to be converted to ext4 first.

The guest image must have an init such as systemd, `sshd` enabled for root logins with keys, and `bash`, `curl` and `tar`. Nothing in the guest should manage `eth0` (netplan, systemd-networkd or DHCP), since the kernel has already configured it. arvm writes `/root/.ssh/authorized_keys`, `/etc/resolv.conf`, `/etc/hostname` and `/etc/hosts` into each copy. Docker images have no init, so an OCI image needs one installed, for example:

```dockerfile
FROM ubuntu:22.04
RUN apt-get update \
 && apt-get install -y --no-install-recommends systemd-sysv openssh-server ca-certificates curl tar sudo \
 && systemctl enable ssh \
 && rm -rf /var/lib/apt/lists/*
```

`systemd-sysv` provides `/sbin/init`; the `systemd` package alone does not. Set `instance.nested: true` to install Docker in the VM for workflows that need it. `instance.arch` is ignored, since VMs use the host's architecture. Pool names must use only lowercase letters, digits and `-`, and be at most 49 characters, since runner names are used as the VM hostname.

**Networking.** With `nat` enabled, arvm turns on `net.ipv4.ip_forward` and adds an iptables `MASQUERADE` rule for `subnet` in the `nat` table. Docker sets the `FORWARD` policy to `DROP`, so arvm also accepts traffic from the subnet, and replies to it, in the `DOCKER-USER` chain when it exists and in `FORWARD` otherwise.

**Console logs.** Each VM's serial console is written to `data_dir/instances/<runner name>/console.log`.

**systemd.** The shipped `configs/systemd/arvm.service` runs as the `arvm` user with hardening options that block what this backend needs: `PrivateDevices` hides `/dev/kvm`, TAP and loop devices, `ProtectKernelTunables` blocks `sysctl`, `ProtectSystem=strict` makes `/run` read-only so iptables can't take its lock, `ProtectKernelModules` blocks loading `tun`, `loop` and `nf_nat`, and `RestrictSUIDSGID` makes `tar` fail on the setuid binaries in OCI images. Its default `KillMode=control-group` also stops every VM when arvm restarts. Add a drop-in such as `/etc/systemd/system/arvm.service.d/firecracker.conf`:

```ini
[Service]
User=root
Group=root
PrivateDevices=no
ProtectKernelTunables=no
ProtectKernelModules=no
NoNewPrivileges=no
RestrictNamespaces=no
RestrictSUIDSGID=no
ProtectSystem=full
ReadWritePaths=/var/lib/arvm
KillMode=process
```

Add a custom `data_dir` to `ReadWritePaths` if it is outside `/var/lib/arvm`. With `KillMode=process`, VMs keep running across arvm restarts, and runners that failed are cleaned up by the usual stale runner cleanup.

## CLI Reference

### arvm (Server)

```bash
# Start the server
arvm serve --config config.yaml

# Show version
arvm version
```

### arvmctl (Management)

```bash
# List runners
arvmctl runner list
arvmctl runner list --pool linux-runners --state idle

# View runner logs
arvmctl runner logs <runner-id>
arvmctl runner logs <runner-id> --follow

# Delete a runner
arvmctl runner delete <runner-id>

# List pools
arvmctl pool list

# Get pool status
arvmctl pool status linux-runners

# Enable/disable pool
arvmctl pool enable linux-runners
arvmctl pool disable linux-runners

# View job history
arvmctl job list --since 24h
arvmctl job list --since 1h --pool linux-runners

# Validate configuration
arvmctl config validate --config config.yaml
```

## HTTP API

### Endpoints

| Method | Path | Description |
|--------|------|-------------|
| GET | `/health` | Health check |
| GET | `/api/v1/runners` | List runners |
| GET | `/api/v1/runners/{id}` | Get runner details |
| GET | `/api/v1/runners/{id}/logs` | Get runner logs |
| DELETE | `/api/v1/runners/{id}` | Force terminate runner |
| GET | `/api/v1/pools` | List pools |
| GET | `/api/v1/pools/{name}/status` | Get pool status |
| POST | `/api/v1/pools/{name}/enable` | Enable pool |
| POST | `/api/v1/pools/{name}/disable` | Disable pool |
| GET | `/api/v1/jobs` | List job history |
| GET | `/api/v1/metrics` | Get metrics |

### Example Requests

```bash
# Health check
curl http://localhost:8443/health

# List runners
curl http://localhost:8443/api/v1/runners

# Get pool status
curl http://localhost:8443/api/v1/pools/linux-runners/status

# With authentication
curl -H "Authorization: Bearer <token>" http://localhost:8443/api/v1/runners
```

## Systemd Service

```bash
# Copy service file
sudo cp configs/systemd/arvm.service /etc/systemd/system/

# Edit configuration path in service file
sudo systemctl edit arvm

# Enable and start
sudo systemctl enable arvm
sudo systemctl start arvm

# Check status
sudo systemctl status arvm
journalctl -u arvm -f
```

## Metrics

Prometheus metrics are available at `/api/v1/metrics`:

| Metric | Type | Description |
|--------|------|-------------|
| `arvm_runners_total` | Gauge | Total runners by pool and state |
| `arvm_jobs_total` | Counter | Total jobs processed |
| `arvm_job_duration_seconds` | Histogram | Job execution duration |
| `arvm_runner_provisioning_duration_seconds` | Histogram | Runner provisioning time |
| `arvm_api_requests_total` | Counter | API requests by method/path/status |
| `arvm_queue_size` | Gauge | Current job queue size |
| `arvm_active_jobs` | Gauge | Currently running jobs |

## Development

```bash
# Run tests
make test

# Run tests with coverage
make test-coverage

# Run backend integration tests (Linux, uses sudo). Each backend's tests
# skip unless its variables are set; see .github/workflows/integration.yml
# for how CI installs each backend.
ARVM_IT_INCUS_IMAGE=images:ubuntu/24.04 \
ARVM_IT_INCUS_VM_IMAGE=images:ubuntu/24.04 \
ARVM_IT_LXD_IMAGE=ubuntu:24.04 \
ARVM_IT_DOCKER_IMAGE=nestybox/ubuntu-jammy-systemd-docker \
make test-integration

# Firecracker needs downloaded assets and a test image first
sudo scripts/firecracker-test-assets.sh tmp/firecracker
docker build -t arvm-fc-test internal/backend/firecracker/testdata
ARVM_FC_KERNEL=$PWD/tmp/firecracker/vmlinux \
ARVM_FC_ROOTFS=$PWD/tmp/firecracker/rootfs.ext4 \
ARVM_FC_BINARY=$PWD/tmp/firecracker/firecracker \
ARVM_FC_OCI_IMAGE=arvm-fc-test \
make test-integration INTEGRATION_BACKENDS=firecracker

# Kata needs to be installed and registered with Docker first
sudo scripts/kata-setup.sh
docker build -t arvm-kata-test internal/backend/docker/testdata
ARVM_IT_DOCKER_KATA_IMAGE=arvm-kata-test \
make test-integration INTEGRATION_BACKENDS=docker

# Build
make build

# Clean
make clean

# Format code
go fmt ./...

# Lint
golangci-lint run
```

## Architecture

```
┌─────────────────────────────────────────────────────────────┐
│                      GitHub Actions                          │
└─────────────────────┬───────────────────────────────────────┘
                      │ Long-poll HTTPS
┌─────────────────────▼───────────────────────────────────────┐
│                    Scale Set Listener                        │
└─────────────────────┬───────────────────────────────────────┘
                      │
┌─────────────────────▼───────────────────────────────────────┐
│                    Job Dispatcher                            │
└─────────────────────┬───────────────────────────────────────┘
                      │
┌─────────────────────▼───────────────────────────────────────┐
│                    Pool Manager                              │
│                  (Label Matching)                            │
└─────────────────────┬───────────────────────────────────────┘
                      │
┌─────────────────────▼───────────────────────────────────────┐
│                   Runner Manager                             │
│              (Lifecycle Management)                          │
└─────────────────────┬───────────────────────────────────────┘
                      │
┌─────────────────────▼───────────────────────────────────────┐
│                 Backend Coordinator                          │
├─────────────┬─────────────┬─────────────┬──────────────────┤
│  Orbstack   │  Incus VM   │   Incus     │  LXD, Docker,    │
│  Backend    │  Backend    │  Container  │  Firecracker     │
└─────────────┴─────────────┴─────────────┴──────────────────┘
```

## License

MIT License - see LICENSE file for details.
