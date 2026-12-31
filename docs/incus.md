# Incus

[Incus](https://linuxcontainers.org/incus/) runs both containers and VMs, on Linux. `incus-container` is the lightest option and works on small machines. `incus-vm` isolates jobs better and needs KVM. Containers share the host's kernel, so use `incus-vm` for code you do not trust. See [Choosing a backend](backends.md#choosing-a-backend).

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
- Each entry in `settings` is passed to `incus launch` as `-c key=value`. A setting overrides the config that arvm sets itself, such as `limits.cpu` from `cpus`, `limits.memory` from `memory_mb`, `security.nesting` from `nested` and `cloud-init.user-data` from `user_data`. Only `user.arvm.server` cannot be set, since arvm [marks its instances](architecture.md#when-arvm-forgets-an-instance) with it.
- `remote` selects an Incus remote. See [Multiple hosts](multiple-hosts.md).
- `disk_gb` sets the size of the root disk. See [Disk size on Incus and LXD](backends.md#disk-size-on-incus-and-lxd).
- `disk_mb_per_second` and `network_mbit_per_second` limit the speed of each runner. See [Disk and network speed](backends.md#disk-and-network-speed).
- `network` and `profiles` select a network and profiles for a pool. See [Networks and profiles](backends.md#networks-and-profiles).
- `user_data` needs an image with cloud-init. See [Installing packages with cloud-init](backends.md#installing-packages-with-cloud-init).

## Docker in Incus containers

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

With `incus-vm`, Docker needs no such options. See [Nested containers](nested-containers.md) for what applies to both.

## See also

- [Backends](backends.md) - how Incus compares to the other backends, and what all of them share
- [Multiple hosts](multiple-hosts.md) - using Incus on other machines with `remote`
- [Running as a service](systemd.md#give-the-service-access-to-a-backend) - giving the service access to Incus
- [Configuration](configuration.md#backends) - all backend and pool settings
