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

Each job downloads other images again. A [registry mirror](#registry-mirror) in your network makes that faster.

On the `docker` backend, Docker passes the `proxies` in the `config.json` of its client on to every container, with every runtime. This is the file of the user that runs arvm. Every job can read these addresses, also a password in them.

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
- `pids_limit` and `shm_mb` have no effect. In a test with Kata 4.5.0, a runner could start more processes than allowed, and `/dev/shm` had about half of the VM's memory. The processes of a job still only fill its own VM.
- Do not include Docker in the image. arvm would wait for a daemon that never starts.
- Use Kata's default QEMU configuration. Docker 26 and later add the network after the VM has started, which Firecracker does not support, so containers have no network with Kata's Firecracker configuration. For Firecracker, use the [`firecracker` backend](firecracker.md).

## Registry mirror

Each runner starts with an empty Docker, or with that of its image or base. Its jobs download all other images from Docker Hub, which counts towards the [pull limit](https://docs.docker.com/docker-hub/usage/) for your address. A registry mirror in your network keeps the images. arvm does not run one itself, but you can start the official `registry` image on any machine with Docker:

```bash
docker run -d --restart always -p 5000:5000 -v mirror:/var/lib/registry \
  -e REGISTRY_PROXY_REMOTEURL=https://registry-1.docker.io registry:3
```

`-p 5000:5000` opens the port on all addresses of the machine. To open it only for the runners on that machine, put the address of their bridge in front, such as `-p 10.0.0.1:5000:5000`. This mirror needs no login, so everyone who reaches the port can download from it. Then set its address on the pool:

```yaml
pools:
  - name: linux-x64
    backend: incus-vms
    labels: [self-hosted, linux, x64]
    instance:
      image: images:ubuntu/24.04
      nested: true
      docker_mirror: http://192.168.1.20:5000
    max_runners: 4
    ephemeral: true
```

### What you trust the mirror with

- **Its images:** the mirror decides what is in an image with a tag, such as `node:24`. Whoever controls it can run code in your jobs. Only images that a job names by their digest are safe from that.
- **The way to it:** with `http://`, this is also true for everyone who can change the traffic between the runners and the mirror. Use that only in a network you trust, and `https://` otherwise.
- **Logins of jobs:** if a job logs in to Docker Hub, Docker can send this login to the mirror too, depending on how Docker stores images. So only use a mirror you trust.
- **Do not give the mirror a login for Docker Hub.** Every job could then download the private images of that account.
- **Its disk:** jobs can fill it with public images.
- **Bases:** an image that a `setup_script` pulled from the mirror stays in the [base](backends.md#cloning-runners-from-a-base) until arvm builds a new one.
- **A blocked network:** if a firewall [keeps jobs out of your network](workflows.md#public-repositories), allow only the address and the port of the mirror.

### What uses the mirror

Docker only supports mirrors for Docker Hub:

| | Uses the mirror |
|---|---|
| `docker pull` and `docker run`, `container:` jobs and service containers, with images from Docker Hub | Yes |
| `docker build` with the default builder | Yes |
| Images from `ghcr.io`, `quay.io`, `mcr.microsoft.com` and others | No |
| `docker buildx` with the `docker-container` driver, which `docker/setup-buildx-action` creates by default | No, it has its own configuration |

It works the same for pools of [Gitea](gitea.md), whose jobs use the Docker in the instance too. For `docker/setup-buildx-action`, set the mirror in the workflow. The second section is only for a mirror without TLS:

```yaml
steps:
  - uses: docker/setup-buildx-action@v3
    with:
      buildkitd-config-inline: |
        [registry."docker.io"]
          mirrors = ["192.168.1.20:5000"]
        [registry."192.168.1.20:5000"]
          http = true
```

### Where the mirror can run

| Type | The mirror can run on |
|---|---|
| `orbstack` with `isolate_network`, the default | Another machine in the network, or a container of the same Orbstack at the container's own address. This address can change when the container is created again, and its name `<name>.orb.local` does not work. Not on the Mac itself or in another Orbstack machine |
| `orbstack` with `isolate_network: "false"` | Also on the Mac, as `http://host.orb.internal:<port>`, or in another Orbstack machine. Jobs can then [reach other servers on the Mac](backends.md#isolated-machines) too, so a mirror alone is no good reason for this setting |
| `incus-vm`, `incus-container`, `lxd` | The host, with the address of its bridge, or another machine |
| `docker` with Sysbox | The host, with the address of the bridge of the pool's [network](#network-and-limits-of-docker-containers), or another machine |
| `docker` with Kata Containers | No effect, since Docker does not run in these containers |
| `firecracker` | The host, with an address that the VMs can route to, or another machine |

A public mirror such as `https://mirror.gcr.io` works everywhere. It avoids Docker Hub's limit, but only has images that are used often, and saves no bandwidth.

If the mirror does not answer, Docker uses Docker Hub, but each download can wait first. That took about 15 seconds in a test with a mirror that was stopped, and 90 seconds with one whose address did not answer at all. arvm does not check the mirror.

### How arvm sets it

- arvm sets `registry-mirrors` in `/etc/docker/daemon.json` of the instance and keeps the other settings in the file, also those from `user_data`. It replaces other mirrors. If the file is not valid JSON, the runner fails.
- Docker that arvm installs starts with the mirror. If Docker already runs, arvm waits until it answers and lets it read the file again, without a restart. If Docker does not take over the mirror, the runner's log says so and jobs use Docker Hub. The build of a [base](backends.md#cloning-runners-from-a-base) fails instead.
- The [setup script](backends.md#preparing-images-and-tools) runs later, so images that it pulls come from the mirror too. If it is the script that installs Docker, the mirror has no effect.
- Do not start `dockerd` with `--registry-mirror` in the image. Docker does not start if the file has mirrors too. If it already ran before arvm wrote the file, a job that restarts Docker fails for the same reason.
- Do not set a mirror for an image whose Docker runs in rootless mode or only on another socket. arvm cannot reach that Docker, so the runner fails after two minutes.

## Raspberry Pi

A 64-bit OS is required. Recent Raspberry Pi OS kernels on the Pi 5 may use 16K memory pages, which some container images do not support. To switch to a kernel with 4K pages, add this to `config.txt` and reboot:

```ini
kernel=kernel8.img
```

## See also

- [Backends](backends.md) - comparison of all backends
- [Firecracker](firecracker.md#images) - Docker in microVMs
- [Multiple hosts](multiple-hosts.md) - using several Docker or Incus hosts
