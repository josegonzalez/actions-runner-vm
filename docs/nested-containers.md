# Nested containers

Workflows that run `docker` commands, service containers or `container:` jobs need Docker inside the runner. This guide shows how to provide it without giving jobs control over the host.

Sharing the host's Docker socket with the runner is a common shortcut. It also lets any job start a privileged container on the host, which amounts to root access. Each option below gives the runner a Docker daemon of its own instead.

| Option | Isolation | Docker inside the runner |
|--------|-----------|--------------------------|
| [Incus containers](#incus-containers) | Container | Yes |
| [Docker with Sysbox](#docker-with-sysbox) | Container | Yes |
| [Docker with Kata Containers](#docker-with-kata-containers) | VM | No |
| VMs: `incus-vm`, `lxd`, [`firecracker`](firecracker.md) | VM | Yes |

With `instance.nested: true`, arvm installs Docker in the instance before the runner, unless the image already has it. The installation takes time for every runner, so include Docker in the image if you use it often. Except on the `docker` backend, a runner only gets jobs once its Docker daemon responds, and fails if that takes longer than two minutes. With [cloning on Orbstack](backends.md#cloning-runners-from-a-base), Docker is only installed when a base is built.

Jobs run as a [normal user](backends.md#the-user-that-runs-jobs), which arvm adds to the group `docker`, so they use Docker without `sudo`. If the image has Docker but no such group, runners with `nested: true` fail with an error that says so. Run `groupadd docker` in the image, or set `instance.user: root`. Package installations of Docker create the group.

To have the container images of your jobs ready as well, pull them in a [setup script](backends.md#preparing-images-and-tools).

## Incus containers

Set `nested: true` on the pool. Docker cannot work in a default Incus container, so arvm also enables `security.nesting` and lets Incus handle the `mknod` and `setxattr` system calls.

```yaml
backends:
  - name: pi1
    type: incus-container
    remote: pi1

pools:
  - name: pi1-runners
    backend: pi1
    labels: [self-hosted, linux, arm64]
    instance:
      image: images:ubuntu/22.04
      nested: true
    max_runners: 2
    ephemeral: true
```

If Docker needs more than that, pass other Incus instance options through the backend's `settings`.

## Docker with Sysbox

Use this on hosts that already run Docker. [Sysbox](https://github.com/nestybox/sysbox) is a container runtime whose containers can run their own Docker daemon without `--privileged`. It must be installed on each Docker host.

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
    max_runners: 2
    ephemeral: true
```

- `remote` is a Docker host. Without it, arvm uses the local daemon.
- `settings.runtime` is `sysbox-runc` by default.
- The image must contain an init, Docker, `bash`, `curl` and `tar`, and should contain `sudo`. Nestybox's `systemd-docker` images do, as do images built on them. It can also [contain the Actions runner](backends.md#images-that-contain-the-runner).
- `disk_gb` is ignored, because Docker can only limit a container's disk with some storage drivers.
- If the `config.json` of Docker's client has `proxies`, Docker passes them on to every container, so jobs can read them. That includes a password in the address. It applies to the configuration of the user that runs arvm, with every runtime.

**Ubuntu 25.04 and later:** containers fail to start with `failed to pre-register with sysbox-fs`, because AppArmor only allows FUSE mounts in a few directories. Install `fuse3` and add these lines to `/etc/apparmor.d/local/fusermount3`:

```text
mount fstype=@{fuse_types} options=(nosuid,nodev) options in (ro,rw) -> /var/lib/sysboxfs/**/,
umount /var/lib/sysboxfs/**/,
```

Then load the change:

```bash
sudo apparmor_parser -r /etc/apparmor.d/fusermount3
```

## Docker with Kata Containers

[Kata Containers](https://katacontainers.io/) runs each container in its own VM. It suits hosts that already run Docker and have KVM, when isolation matters more than nesting. Nested containers do not work here: with `nested: true` Docker is installed, but its daemon is not started.

Install a [Kata release](https://github.com/kata-containers/kata-containers/releases) and make its `containerd-shim-kata-v2` available in `PATH`, for example with a link in `/usr/local/bin`. Register it in `/etc/docker/daemon.json` and restart Docker:

```json
{
  "runtimes": {
    "kata": { "runtimeType": "io.containerd.kata.v2" }
  }
}
```

Then select the runtime:

```yaml
backends:
  - name: kata
    type: docker
    settings:
      runtime: kata
```

- The image must keep running on its own, since the container has no init. An entrypoint such as `sleep infinity` works. It also needs `bash`, `curl` and `tar`, should contain `sudo`, and can [contain the Actions runner](backends.md#images-that-contain-the-runner).
- Do not include Docker in the image. arvm would wait for a daemon that never starts.
- Use Kata's default QEMU configuration. Docker 26 and later add the network after the VM has started, which Firecracker does not support, so containers have no network with Kata's Firecracker configuration. For Firecracker, use the [`firecracker` backend](firecracker.md).

## Raspberry Pi

A 64-bit OS is required. Recent Raspberry Pi OS kernels on the Pi 5 may use 16K memory pages, which some container images do not support. To switch to a kernel with 4K pages, add this to `config.txt` and reboot:

```ini
kernel=kernel8.img
```

## See also

- [Backends](backends.md) - comparison of all backends
- [Firecracker](firecracker.md#images) - Docker in microVMs
- [Multiple hosts](multiple-hosts.md) - using several Docker or Incus hosts
