# Orbstack

Use the `orbstack` backend to run Linux jobs on a Mac. Each runner is an [Orbstack](https://orbstack.dev/) machine. arvm needs its `orb` CLI, and always uses the Orbstack of the Mac that it runs on.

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

## Cloning runners from a base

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

- **First runner:** if there is no base, the first runner waits until arvm has built one. That takes as long as setting up a runner without cloning, plus a few seconds. Other runners that need the same base wait too. A build may take 30 minutes, or 60 with a [`setup_script`](backends.md#preparing-images-and-tools). If it fails, so do the runners that wait for it. It also fails if the `user_data` or `setup_script` file changes while the base is built, or if Docker does not start with `nested`.
- **Sharing:** pools share a base if they have the same image, architecture, isolation settings, `nested`, `docker_mirror`, `user`, and contents of `user_data` and `setup_script`. Limits can differ, since arvm sets them on each clone. A change to any of the others, or to the runner version, leads to a new base.
- **Updates:** a base does not change after it was built. Once it is older than `base_max_age`, arvm builds a new one in the background, with the current packages and image. Runners use the old base until then. If the build fails, arvm logs the error, keeps the old base and tries again after an hour at the earliest.
- **cloud-init:** it does not run again in a clone, so `packages` and `runcmd` only take effect when a base is built, like the `setup_script`. Only what cloud-init runs at every boot, such as `bootcmd`, runs again.
- **Secrets:** a base never runs a job, and holds no runner registration. It does hold what your `user_data` and `setup_script` put there, and every job can read that.
- **Generated files:** all clones share what was generated while the base was set up, except for the machine ID. See [Files that must differ between clones](#files-that-must-differ-between-clones).
- **Disk space:** a base takes a few GB on your Mac, in addition to the `disk_gb` of each runner. Clones share the base's data, so they only take space for what they add or change, and only that counts towards `disk_gb`. In a clone, `df` shows the disk of all machines and not this limit.
- **Several servers:** run only one arvm server with cloning on each Mac. Two would delete each other's bases.

Bases are Orbstack machines named `arvm.base.<hash>.<build time>`, and `arvm.build.<hash>.<build time>` until they are complete. When arvm starts, it deletes unfinished ones and those that no pool uses anymore.

If you turn cloning off for all backends, arvm no longer looks for bases and leaves them in place. To delete one by hand, find its name with `orb list`:

```bash
orb delete arvm.base.1f2e3d4c5b6a.202612251134
```

Deleting a base does not affect the runners that were cloned from it.

### Files that must differ between clones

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

## Isolated machines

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
| `isolate_network` | Same as `isolated` | Runners also cannot connect to servers that run directly on your Mac, or to other Orbstack machines. They can still reach Docker containers, see below. They keep internet access. Needs `isolated`. |

Backend settings are strings, so TOML and JSON configuration files need quotes around the value: `"false"`. YAML does not.

**Network isolation does not cover Docker containers** in Orbstack. Runners can connect to them at the containers' own addresses, also if no port is published. So do not run containers that need no login on the same Mac, if jobs should not reach them.

With `isolate_network: "false"` or `isolated: "false"`, jobs can also reach servers that only listen on the Mac's `localhost`, such as arvm's API. Containers of a `docker` backend on a Mac can too. On a Mac, the API [needs a token by default](http-api.md#jobs-on-a-mac) with most backends.

arvm passes none of its own environment on to the machines, except for the language and the type of the terminal. [Proxy variables](#proxy-on-orbstack) and those that `ORBENV` or `WSLENV` name do not get there either.

Docker still works inside isolated runners, with [`nested: true`](nested-containers.md).

All Orbstack machines share one Linux kernel, even isolated ones, so a kernel exploit in a job can still escape. Do not use this backend for code you do not trust. See [Orbstack's security model](https://docs.orbstack.dev/machines/isolated).

## Free disk space

All Orbstack machines keep their disks in files on your Mac, which grow as jobs write. If that disk fills up, jobs fail in the middle of a step, and the rest of the Mac suffers too. With `min_free_disk_gb`, arvm creates no runners while less space is free:

```yaml
backends:
  - name: orbstack-local
    type: orbstack
    min_free_disk_gb: 40
```

- **What counts:** the free space of the disk with Orbstack's data, `~/Library/Group Containers/HUAQ24HBR6.dev.orbstack/data`, in GB of 1024 MB, like `disk_gb`. If that directory is missing or cannot be read, arvm reads that of the home directory instead, which is the same disk unless Orbstack's data was moved. macOS can free more space on demand than it reports as free.
- **When:** arvm reads it when it starts, before the first runner, and then every 30 seconds.
- **Too little:** the backend's pools get no runners, also none for `min_runners`, and arvm takes no jobs for them from GitHub, as for a [backend that does not work](multiple-hosts.md#hosts-that-are-down). New jobs go to other pools with the same labels, or wait on GitHub or Gitea. arvm logs a warning with the free space and the limit. Existing runners are not stopped. No [base](#cloning-runners-from-a-base) is rebuilt either, since that only starts when a runner is created.
- **Enough again:** arvm logs it at the next reading, and the pools get runners within about 10 seconds after that.
- **Cannot be read:** arvm logs a warning, and creates runners as if there were enough space, so that a broken check does not stop all jobs. It reads again 30 seconds later.
- **Not a guarantee:** runners that start before the next reading all see the same value, and running jobs keep writing. Leave room for that: what a few jobs write at the same time, plus the size of a base with cloning.
- **Where it shows:** in the log and in [`arvm doctor`](command-reference.md#check-the-setup). The [pool status](http-api.md#pool-fields) and the dashboard do not show it, and `available` stays `true`.
- **Changing the value** needs a restart.

## Proxy on Orbstack

`HTTPS_PROXY`, `HTTP_PROXY` and `NO_PROXY` in the environment of the server only apply to arvm itself, and do not reach the runners. If runners need a proxy, there are two ways:

- **Orbstack's own setting:** by [Orbstack's documentation](https://docs.orbstack.dev/machines/network), machines follow the proxy settings of macOS without any variables. `orb config set network_proxy <address>` sets another proxy, and `orb config set network.proxy.exclude <hosts>` the exceptions. This counts for all machines and containers of Orbstack, not only for arvm's.
- **Only for some pools:** add the variables to `/etc/environment` with the pool's `user_data`. arvm's setup, the runner and its jobs then use them. cloud-init itself does not read this file, so its `packages` need the settings below `apt`, and commands in `runcmd` need the variables in the command. Set both kinds of addresses, since Ubuntu's package sources use `http://`. Every job can read these addresses, also a password in them:

```yaml
#cloud-config
apt:
  http_proxy: http://proxy.example.com:3128
  https_proxy: http://proxy.example.com:3128
write_files:
  - path: /etc/environment
    append: true
    content: |
      http_proxy=http://proxy.example.com:3128
      https_proxy=http://proxy.example.com:3128
      no_proxy=localhost,.internal.example.com
```

## See also

- [Backends](backends.md) - how Orbstack compares to the other backends, and what all of them share
- [Getting started](getting-started.md) - from the installation to the first job on a Mac
- [Nested containers](nested-containers.md) - Docker inside runners, and a registry mirror
- [Configuration](configuration.md#backends) - all backend and pool settings
