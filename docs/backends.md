# Backends

A backend creates the VMs and containers that runners run in. arvm drives each one through its command line tool, which must be installed on the machine that runs arvm.

## Choosing a backend

The main question is how far apart jobs must be kept. Containers start faster and use less memory, but share the host's kernel, so a kernel exploit in a job can reach the host. VMs have their own kernel. Prefer one for code you do not trust, such as pull requests from forks. See [Public repositories](workflows.md#public-repositories) for what else to set.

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

arvm installs the runner into each new instance, or into the base that [runners are cloned from](#cloning-runners-from-a-base), so an image does not have to contain it. It must provide `bash`, `curl` and `tar`, and have internet access. Commands and jobs run as root, in `/home/runner` if that directory exists and in `/root` otherwise.

Installing tools in every job is slow. If your jobs need the same packages each time, build an image that contains them, or [install them with cloud-init](#installing-packages-with-cloud-init). On Orbstack, [cloning](#cloning-runners-from-a-base) installs everything only once.

## Resource limits

A pool's `instance.cpus`, `instance.memory_mb` and `instance.disk_gb` limit what each runner can use. Without them, the backend's own defaults apply.

| Type | `cpus` and `memory_mb` | `disk_gb` |
|------|------------------------|-----------|
| `orbstack` | Yes, with Orbstack 2.2.0 or later | Yes, with Orbstack 2.2.0 or later |
| `incus-container` | Yes | Yes, if the [storage pool](#disk-size-on-incus-and-lxd) supports it |
| `incus-vm`, `lxd` | Yes | Yes |
| `docker` | Yes | No |
| `firecracker` | Yes | Yes, 10 by default |

### Disk size on Incus and LXD

arvm takes the root disk from the instance's profiles and changes its size, so the storage pool and other options set there still apply.

- The root disk must be named `root` in the profile, as it is in the default one. Otherwise runners fail to start while `disk_gb` is set.
- The disk must be large enough for the image. If it is not, creating the runner fails with an error that mentions `disk_gb`.
- Containers in a `dir` storage pool are only limited if the host's file system is ext4 or XFS with project quotas enabled. Otherwise Incus ignores the size, and arvm cannot detect that. Use a pool with another driver, such as `zfs` or `btrfs`. VMs are not affected.

## Installing packages with cloud-init

The images that runners start from are often minimal. They have no `git`, `make` or C compiler, for example, which GitHub's own runners do. Set a pool's `instance.user_data` to the path of a [cloud-init](https://cloudinit.readthedocs.io/) file to install what its jobs need:

```yaml
pools:
  - name: linux-x64
    backend: orbstack-local
    labels: [self-hosted, linux, x64]
    instance:
      image: ubuntu:24.04
      user_data: /etc/arvm/user-data.yaml
    max_runners: 4
    ephemeral: true
```

For example, this file installs a few packages:

```yaml
#cloud-config
package_update: true
packages:
  - build-essential
  - git
  - jq
```

- cloud-init runs for every runner, before the runner is registered, so each package adds to the startup time. [`min_runners`](configuration.md#pools) hides that delay. With [cloning](#cloning-runners-from-a-base), cloud-init only runs when a base is built.
- If cloud-init fails or takes longer than 15 minutes, so does the runner, and the error is in its logs. Errors that cloud-init can recover from, such as an unknown key, do not count.
- Keep `#cloud-config` as the first line. Without it, cloud-init ignores the file, and arvm does not detect that.
- arvm refuses to start if it cannot read the file, and reads it again for each runner. With cloning, a changed file leads to a new base.

The image must contain cloud-init. Otherwise runners fail with an error that says so:

| Type | Images with cloud-init |
|------|------------------------|
| `orbstack` | Orbstack's Ubuntu images |
| `incus-container`, `incus-vm` | On the `images:` server, only the variants that end in `/cloud`, such as `images:ubuntu/24.04/cloud` |
| `lxd` | All images on the `ubuntu:` server from 22.04 on, and the variants on `images:` that end in `/cloud` |
| `firecracker` | Your own, see [Firecracker](firecracker.md#cloud-init) |
| `docker` | Not supported, since containers do not run cloud-init. arvm logs a warning at startup. Build an image with the packages instead. |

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
- `cpus`, `memory_mb` and `disk_gb` need Orbstack 2.2.0 or later. With older versions, creating a runner fails while any of them is set. Without them, machines share the resources given to Orbstack.
- Runners cannot access your Mac or its files by default, which needs Orbstack 2.1.2 or later. See [Isolated machines](#isolated-machines).

### Cloning runners from a base

Without cloning, arvm sets up every runner from scratch, and each package adds to the time that takes. With `clone.enabled`, it sets up one machine, the base, and creates the runners as clones of it. A clone is usually ready within seconds:

```yaml
backends:
  - name: orbstack-local
    type: orbstack
    clone:
      enabled: true
      base_max_age: 7d
```

| Setting | Default | Description |
|---------|---------|-------------|
| `clone.enabled` | `false` | Clone runners from a prepared base. Only `orbstack` supports this. |
| `clone.base_max_age` | `7d` | Age after which a base is rebuilt, such as `12h` or `7d`. Must be greater than zero. |

- **First runner:** if there is no base, the first runner waits until arvm has built one. That takes as long as setting up a runner without cloning, plus a few seconds. Other runners that need the same base wait too. A build may take 30 minutes. If it fails, so do the runners that wait for it. It also fails if the `user_data` file changes while the base is created, or if Docker does not start with `nested`.
- **Sharing:** pools share a base if they have the same image, architecture, isolation settings, `user_data` contents and `nested`. Limits can differ, since arvm sets them on each clone. A change to any of the others, or to the runner version, leads to a new base.
- **Updates:** a base does not change after it was built. Once it is older than `base_max_age`, arvm builds a new one in the background, with the current packages and image. Runners use the old base until then. If the build fails, arvm logs the error, keeps the old base and tries again after an hour at the earliest.
- **cloud-init:** it does not run again in a clone, so `packages` and `runcmd` only take effect when a base is built. Only what cloud-init runs at every boot, such as `bootcmd`, runs again.
- **Secrets:** a base never runs a job, and holds no runner registration. It does hold what your `user_data` puts there.
- **Generated files:** all clones share what was generated while the base was set up, except for the machine ID. See [Files that must differ between clones](#files-that-must-differ-between-clones).
- **Disk space:** a base takes a few GB on your Mac, in addition to the `disk_gb` of each runner. Clones share the base's data, so they only take space for what they add or change, and only that counts towards `disk_gb`.
- **Several servers:** run only one arvm server with cloning on each Mac. Two would delete each other's bases.

Bases are Orbstack machines named `arvm.base.<hash>.<build time>`, and `arvm.build.<hash>.<build time>` until they are complete. When arvm starts, it deletes unfinished ones and those that no pool uses anymore.

If you turn cloning off for all backends, arvm no longer looks for bases and leaves them in place. To delete one by hand, find its name with `orb list`:

```bash
orb delete arvm.base.1f2e3d4c5b6a.202612251134
```

Deleting a base does not affect the runners that were cloned from it.

#### Files that must differ between clones

Some packages generate keys or IDs when they are installed, and every clone of the base then has the same ones. For example, `openssh-server` generates the machine's SSH host keys, so a job on one runner could pose as the SSH server of another. This also applies to an image that already contains such files.

Generate them in `bootcmd`, which runs on each clone before services start:

```yaml
#cloud-config
package_update: true
packages:
  - openssh-server
bootcmd:
  - rm -f /etc/ssh/ssh_host_*_key /etc/ssh/ssh_host_*_key.pub
  - if command -v ssh-keygen; then ssh-keygen -A; fi
```

`bootcmd` also runs when the base first boots, before `packages` are installed, so its commands must not fail without them.

### Isolated machines

Two backend settings limit what runners can reach. Both are on by default. Turn them off if your jobs need files on your Mac or other Orbstack machines, or if you use an Orbstack version before 2.1.2, where creating a runner fails otherwise:

```yaml
backends:
  - name: orbstack-local
    type: orbstack
    settings:
      isolated: false
```

| Setting | Default | Effect when `true` |
|---------|---------|--------------------|
| `isolated` | `true` | Runners cannot access files on your Mac or run commands on it. |
| `isolate_network` | Same as `isolated` | Runners also cannot connect to servers on your Mac or to other Orbstack machines. They keep internet access. Needs `isolated`. |

Backend settings are strings, so TOML and JSON configuration files need quotes around the value: `"false"`. YAML does not.

Docker still works inside isolated runners, with [`nested: true`](nested-containers.md).

All Orbstack machines share one Linux kernel, even isolated ones, so a kernel exploit in a job can still escape. Do not use this backend for code you do not trust. See [Orbstack's security model](https://docs.orbstack.dev/machines/isolated).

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
- Each entry in `settings` is passed to `incus launch` as `-c key=value`. A setting overrides the config that arvm sets itself, such as `limits.cpu` from `cpus`, `limits.memory` from `memory_mb`, `security.nesting` from `nested` and `cloud-init.user-data` from `user_data`.
- `remote` selects an Incus remote. See [Multiple hosts](multiple-hosts.md).
- `disk_gb` sets the size of the root disk. See [Disk size on Incus and LXD](#disk-size-on-incus-and-lxd).
- `user_data` needs an image with cloud-init. See [Installing packages with cloud-init](#installing-packages-with-cloud-init).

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
- `disk_gb` sets the size of the root disk. See [Disk size on Incus and LXD](#disk-size-on-incus-and-lxd).
- `user_data` needs an image with cloud-init. See [Installing packages with cloud-init](#installing-packages-with-cloud-init).
- Each entry in `settings` is passed to `lxc launch` as `-c key=value`. A setting overrides the config that arvm sets itself, such as `limits.cpu` from `cpus`, `limits.memory` from `memory_mb` and `cloud-init.user-data` from `user_data`.

## When an instance is ready

arvm waits up to five minutes for an instance before it installs the runner. Starting earlier can fail, because an instance accepts commands before its network works. With [`user_data`](#installing-packages-with-cloud-init), it first waits up to 15 minutes for cloud-init. For [clones](#cloning-runners-from-a-base), these waits apply to the base. With `nested`, arvm also waits up to two minutes after the installation for the Docker daemon to respond, both in the base and in each clone. A runner whose Docker does not start in time fails.

- Incus and LXD instances with systemd are ready once `systemctl is-system-running` reports `running` or `degraded`. Services that start slowly delay every runner, so disable the ones you do not need in the image.
- Docker containers whose image includes Docker are ready once the inner Docker daemon responds. If the image does not include it, arvm does not wait for the Docker that `nested` installs, since it [may never start](nested-containers.md#docker-with-kata-containers).
- Other instances are ready as soon as they can run commands.

Without `nested`, arvm does not check whether Docker runs, even if the image has it, except on the `docker` backend. Set `nested: true` if your jobs need Docker from the start.

After the installation, arvm checks that the Actions runner starts. If it does not, for example because a library is missing, the setup fails with `the Actions runner does not start in this image` and the runner's output. arvm installs the libraries on the distributions that the runner's own script knows. On others, the image must have them. This check does not notice every missing library, such as OpenSSL. A runner that lacks one starts, but fails with an error that it [did not connect to GitHub](architecture.md#runners-that-do-not-connect).

## See also

- [Nested containers](nested-containers.md) - the Docker backend, and Docker inside runners
- [Firecracker](firecracker.md) - host setup and images for microVMs
- [Multiple hosts](multiple-hosts.md) - using `remote`
- [Configuration](configuration.md#backends) - all backend and pool settings
