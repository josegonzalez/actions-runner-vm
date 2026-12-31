# LXD

Use the `lxd` backend if you already run [LXD](https://canonical.com/lxd). It always creates VMs, so the host needs KVM. For containers, use [Incus](incus.md).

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
- `disk_gb` sets the size of the root disk. See [Disk size on Incus and LXD](backends.md#disk-size-on-incus-and-lxd).
- `disk_mb_per_second` and `network_mbit_per_second` limit the speed of each runner. See [Disk and network speed](backends.md#disk-and-network-speed).
- `network` and `profiles` select a network and profiles for a pool. See [Networks and profiles](backends.md#networks-and-profiles).
- `user_data` needs an image with cloud-init. See [Installing packages with cloud-init](backends.md#installing-packages-with-cloud-init).
- Each entry in `settings` is passed to `lxc launch` as `-c key=value`. A setting overrides the config that arvm sets itself, such as `limits.cpu` from `cpus`, `limits.memory` from `memory_mb` and `cloud-init.user-data` from `user_data`. Only `user.arvm.server` cannot be set, since arvm [marks its instances](architecture.md#when-arvm-forgets-an-instance) with it.

## See also

- [Backends](backends.md) - how LXD compares to the other backends, and what all of them share
- [Nested containers](nested-containers.md) - Docker inside runners
- [Multiple hosts](multiple-hosts.md) - using LXD on other machines with `remote`
- [Running as a service](systemd.md#give-the-service-access-to-a-backend) - giving the service access to LXD
- [Configuration](configuration.md#backends) - all backend and pool settings
