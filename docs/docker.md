# Docker

The `docker` backend runs each runner as a container on a Linux host that has Docker. The [runtime](#choosing-a-runtime) decides how far apart jobs are kept, and whether they can use Docker themselves.

## Choosing a runtime

| Runtime | Isolation | Docker inside the runner |
|---------|-----------|--------------------------|
| [Sysbox](#docker-with-sysbox), the default | Container | Yes |
| [Kata Containers](#docker-with-kata-containers) | VM | No |

With Sysbox, runners share the host's kernel, so a kernel exploit in a job can reach the host. Use Kata Containers or a VM for code you do not trust. See [Choosing a backend](backends.md#choosing-a-backend).

Docker passes the `proxies` in the `config.json` of its client on to every container, with every runtime. This is the file of the user that runs arvm. Every job can read these addresses, also a password in them.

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
- `disk_mb_per_second` and `network_mbit_per_second` are ignored too. Docker needs the path of the host's disk for the first one, and has no option for the second.

### Network and limits of Docker containers

A pool can use another network than Docker's default one, limit the number of processes, and have a larger `/dev/shm`, which some browser tests need:

```yaml
pools:
  - name: browser-tests
    backend: pi1-docker
    labels: [self-hosted, linux, browser]
    instance:
      image: nestybox/ubuntu-jammy-systemd-docker
      memory_mb: 4096
      network: runners
      pids_limit: 4096
      shm_mb: 1024
    max_runners: 2
    ephemeral: true
```

- `network` is the name of a network that exists on the Docker host, such as one from `docker network create runners`. It has letters, digits, `_`, `.` and `-`, and starts with a letter or digit. `host` and `none` are errors, since they would remove the isolation or the internet. If the network is missing, creating a runner fails, and [`arvm doctor`](command-reference.md#check-the-setup) finds that before.
- **What jobs can reach:** the runners of the pool can connect to each other and to all other containers in that network, also on ports that are not published. arvm does not check what else is in it, so use a network that only has runners.
- **DNS in another network:** there, nested containers in Docker's default network, such as those of `docker run` and `docker build`, use Google's DNS servers `8.8.8.8` and `8.8.4.4`, since they cannot use the one that Docker provides. Names of your own network are then sent to Google too, and are not found. To change that, or if your network blocks these servers, set [`dns`](https://docs.docker.com/reference/cli/dockerd/) in `/etc/docker/daemon.json` of the image. Containers in a network of their own use Docker's DNS server instead. GitHub's runner creates such a network for `container:` and `services:`.
- `pids_limit` counts the processes and threads of the runner and its nested containers together. Without it, a job that starts processes without end can affect the whole host.
- `shm_mb` is for jobs that run in the runner itself. What they write there counts towards `memory_mb`. A job's own container has a separate `/dev/shm` with 64 MB. To change that, set `options: --shm-size=1g` below `container:` in the workflow.

### Sysbox on Ubuntu 25.04 and later

Containers fail to start with `failed to pre-register with sysbox-fs`, because AppArmor only allows FUSE mounts in a few directories. Install `fuse3` and add these lines to `/etc/apparmor.d/local/fusermount3`:

```text
mount fstype=@{fuse_types} options=(nosuid,nodev) options in (ro,rw) -> /var/lib/sysboxfs/**/,
umount /var/lib/sysboxfs/**/,
```

Then load the change:

```bash
sudo apparmor_parser -r /etc/apparmor.d/fusermount3
```

### Sysbox does not start

`sysbox-fs`, a service of Sysbox, [sometimes hangs when it starts](https://github.com/nestybox/sysbox/issues/1047). Sysbox then stays off, and every runner fails with `failed to get sysbox-fs mountpoint`. If `systemctl is-active sysbox` does not print `active` on the Docker host, start it again:

```bash
sudo systemctl restart sysbox
```

### Commands that never end

Docker can lose the end of an empty input of `docker exec -i`. A command that reads its input to the end then waits forever. In our tests with Docker 29.4.2, that happened to 3 of 2400 commands with Sysbox 0.7.2, and to 49 of 14200 with `runc`. arvm avoids it: its own commands without input read `/dev/null` in the container. Two cases are left:

- [`arvm shell`](command-reference.md#open-a-shell-in-a-runner) without a terminal and with an empty input.
- A `setup_script` that removes or replaces `/dev/null`. The installation can then wait until its time limit.

## Docker with Kata Containers

[Kata Containers](https://katacontainers.io/) runs each container in its own VM. It suits hosts that already run Docker and have KVM, when isolation matters more than nesting. Nested containers do not work here: with `nested: true` Docker is installed, but its daemon is not started.

You need Docker 26 or later, and the kernel modules `vhost_vsock` and `vhost_net`, also after a restart of the host. [Kata's prerequisites](https://github.com/kata-containers/kata-containers/blob/main/docs/installation.md#prerequisites) show how to load them.

1. **Only if arvm already uses this Docker:** run [`arvmctl pause --wait`](command-reference.md#pause), and go on once it has succeeded. It does not wait for [kept machines](configuration.md#keep-the-machine-of-a-failed-job) of failed jobs, which step 5 can stop.
2. Install Kata 4.0 or later from its [`kata-static` archive](https://github.com/kata-containers/kata-containers/blob/main/docs/installation.md#install-from-a-pre-built-release-tarball).
3. **Only if you have your own Kata settings:** put them in a `.toml` file in `/opt/kata/share/defaults/kata-containers/runtime-rs/config.d/`, which a new archive does not overwrite. This runtime uses none of the settings made for the [older one](#katas-older-go-runtime), not even those for security. [Some have another name or are gone](https://github.com/kata-containers/kata-containers/blob/main/docs/migrating-config-go-runtime-to-runtime-rs.md).
4. Add the runtime to `/etc/docker/daemon.json`. Replace an existing `kata` entry as a whole, and keep the rest of the file:

   ```json
   {
     "runtimes": {
       "kata": {
         "runtimeType": "/opt/kata/runtime-rs/bin/containerd-shim-kata-v2",
         "options": {
           "ConfigPath": "/opt/kata/share/defaults/kata-containers/runtime-rs/configuration-qemu-runtime-rs.toml"
         }
       }
     }
   }
   ```

5. Restart Docker, which can stop running containers.
6. **Only if you paused arvm:** run `arvmctl resume`.

Then select the runtime:

```yaml
backends:
  - name: kata
    type: docker
    settings:
      runtime: kata
```

- The image must keep running on its own, since the container has no init. An entrypoint such as `sleep infinity` works. It also needs `bash`, `curl` and `tar`, should contain `sudo`, and can [contain the Actions runner](backends.md#images-that-contain-the-runner).
- `pids_limit` and `shm_mb` have no effect. In a test with Kata 4.5.0, a runner could start more processes than allowed, and `/dev/shm` had about half of the VM's memory. The processes of a job still only fill its own VM.
- Do not include Docker in the image. arvm would wait for a daemon that never starts.
- Use the QEMU configuration, as above. Docker 26 and later add the network after the VM has started, which Firecracker does not support, so containers have no network with Kata's Firecracker configuration. For Firecracker, use the [`firecracker` backend](firecracker.md).

### Kata's older Go runtime

Before Kata 4.0, the default was another runtime, usually at `/opt/kata/bin/containerd-shim-kata-v2`. Kata calls it deprecated, and arvm is not tested with it. You use it if `runtimeType` in `daemon.json` is its path, or a name such as `io.containerd.kata.v2` for which containerd finds it in `PATH`. In our tests with version 4.5.0:

- **Output is missing:** of a setup script that printed three lines with pauses, only the first one was in the runner's log. Error messages can be missing in the same way.
- **A setup script that prints a lot does not end:** one that printed 1.3 MB hung, so its runner fails at the time limit.
- **A command with an empty input blocks its container:** nothing else can run in the container until that command ends, and `docker rm -f` waits too. arvm avoids this for its own commands without input by keeping their input open. It can still happen if arvm stops a command right after its start, or with [`arvm shell`](command-reference.md#open-a-shell-in-a-runner) without a terminal.

None of this happened with the runtime above. To switch to it, follow the steps above.

## See also

- [Backends](backends.md) - how Docker compares to the other backends, and what all of them share
- [Nested containers](nested-containers.md) - what applies to Docker inside runners on every backend
- [Multiple hosts](multiple-hosts.md) - using Docker on other machines with `remote`
- [Running as a service](systemd.md#give-the-service-access-to-a-backend) - giving the service access to Docker
- [Configuration](configuration.md#backends) - all backend and pool settings
