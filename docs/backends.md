# Backends

A backend creates the VMs and containers that runners run in. arvm drives each one through its command line tool, which must be installed on the machine that runs arvm.

## Choosing a backend

The main question is how far apart jobs must be kept. Containers start faster and use less memory, but share the host's kernel, so a kernel exploit in a job can reach the host. VMs have their own kernel. Prefer one for code you do not trust, such as pull requests from forks.

| Type | Isolation | Host | Needs |
|------|-----------|------|-------|
| `orbstack` | Shared Linux VM | macOS | [Orbstack](https://orbstack.dev/) and its `orb` CLI |
| `incus-container` | Container | Linux | [Incus](https://linuxcontainers.org/incus/) |
| `incus-vm` | VM | Linux | Incus and KVM |
| `lxd` | VM | Linux | [LXD](https://canonical.com/lxd) and KVM |
| `docker` | Depends on the runtime | Linux | Docker with [Sysbox](nested-containers.md#docker-with-sysbox) or [Kata Containers](nested-containers.md#docker-with-kata-containers) |
| `firecracker` | VM | Linux | [Firecracker](firecracker.md), KVM and root |

The backends on Linux can also be used from another machine through `remote`, except for `firecracker`.

## Image requirements

arvm installs the runner into each new instance, so an image does not have to contain it. It must provide `bash`, `curl` and `tar`, and have internet access. Commands and jobs run as root, in `/home/runner` if that directory exists and in `/root` otherwise.

Installing tools in every job is slow. If your jobs need the same packages each time, build an image that contains them.

## Orbstack

Use Orbstack to run Linux jobs on a Mac. Each runner is an Orbstack machine.

```yaml
backends:
  - name: orbstack-local
    type: orbstack

pools:
  - name: linux-arm64
    backend: orbstack-local
    labels: [self-hosted, linux, arm64]
    instance:
      image: ubuntu:22.04
      arch: arm64
    max_runners: 4
    ephemeral: true
```

- `instance.arch` is `amd64` by default, which Apple silicon has to emulate. Use `arm64` there unless your jobs need x64.
- CPU, memory and disk settings are ignored. Machines share the resources given to Orbstack.
- Orbstack machines can access files on your Mac. Do not use this backend for code you do not trust.

## Incus

Incus runs both containers and VMs. `incus-container` is the lightest option and works on small machines. `incus-vm` isolates jobs better and needs KVM.

```yaml
backends:
  - name: incus-vms
    type: incus-vm
    project: default

pools:
  - name: incus-runners
    backend: incus-vms
    labels: [self-hosted, linux, x64]
    instance:
      image: images:ubuntu/24.04
      cpus: 2
      memory_mb: 4096
    max_runners: 4
    ephemeral: true
```

- `image` is anything `incus launch` accepts, including the image server's name.
- Each entry in `settings` is passed to `incus launch` as `-c key=value`.
- `remote` selects an Incus remote. See [Multiple hosts](multiple-hosts.md).
- `disk_gb` is ignored. Set the size in the Incus profile instead.

## LXD

Use `lxd` if you already run LXD. It always creates VMs. For containers, use Incus.

```yaml
backends:
  - name: lxd-cluster
    type: lxd
    remote: production
    project: runners

pools:
  - name: lxd-runners
    backend: lxd-cluster
    labels: [self-hosted, linux, x64]
    instance:
      image: ubuntu:24.04
      cpus: 2
      memory_mb: 4096
    max_runners: 4
    ephemeral: true
```

- An image without a server name is taken from `images:`.
- `settings` and `disk_gb` are ignored.

## When an instance is ready

arvm waits up to five minutes for an instance before it installs the runner. Starting earlier can fail, because an instance accepts commands before its network works.

- Incus and LXD instances with systemd are ready once `systemctl is-system-running` reports `running` or `degraded`. Services that start slowly delay every runner, so disable the ones you do not need in the image.
- Docker containers whose image includes Docker are ready once the inner Docker daemon responds.
- Other instances are ready as soon as they can run commands.

## See also

- [Nested containers](nested-containers.md) - the Docker backend, and Docker inside runners
- [Firecracker](firecracker.md) - host setup and images for microVMs
- [Multiple hosts](multiple-hosts.md) - using `remote`
- [Configuration](configuration.md#backends) - all backend and pool settings
