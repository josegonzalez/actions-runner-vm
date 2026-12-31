# Backends

A backend creates the VMs and containers that runners run in. arvm drives each one through its command line tool, which must be installed on the machine that runs arvm.

If this tool fails, for example when it creates an instance, arvm's error has at most the last 2 KiB of the tool's output. If the tool printed a lot, its first messages can be missing there.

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

arvm installs the runner into each new instance, or into the base that [runners are cloned from](#cloning-runners-from-a-base), so an image does not have to [contain it](#images-that-contain-the-runner). It must provide `bash`, `curl` and `tar`, and have internet access. [Gitea pools need other tools](gitea.md#images). It also needs `sha256sum`, which nearly all images have, and should contain `sudo`, since jobs run as [a normal user](#the-user-that-runs-jobs).

Installing tools in every job is slow. If your jobs need the same packages each time, build an image that contains them, or [install them with cloud-init](#installing-packages-with-cloud-init). On Orbstack, [cloning](#cloning-runners-from-a-base) installs everything only once.

### Downloads of the runner

If a backend runs on arvm's own host, arvm downloads the runner once and copies it into each instance or base that needs it. This saves traffic, makes failed downloads less likely if many runners start at once, and helps if the host has a slow connection. Do not expect runners to start faster on a fast one. It works for the Actions runner and for [gitea-runner](gitea.md#images), and there is nothing to set.

- **Backends:** `orbstack` and `firecracker` always run on arvm's host. For `docker`, `incus-container`, `incus-vm` and `lxd`, arvm asks the client whether it uses the server of the host. On other hosts, each instance downloads the runner itself.
- **Files:** they are in the directory `runners`, which only arvm's user can read, in the [data directory](configuration.md#data-directory). There is one for each architecture that instances have, of about 100 to 150 MB for the Actions runner. When arvm starts, it deletes those of other versions.
- **Fallback:** instances download the runner themselves if arvm cannot download or save it, and arvm logs a warning. It tries again after 5 minutes. If the copy only fails in one instance, for example since its disk is full, only that instance downloads the runner. It also does not download the runner if that would leave less than 1 GB free, if the data directory does not exist, or if GitHub does not say the checksum.
- **Images:** they still need `curl` for these cases.

**Check of the Actions runner:** arvm asks `api.github.com` for the SHA-256 checksum of the Actions runner once after each start, also if you use GitHub Enterprise Server. Each instance compares the file that it gets with it before it unpacks anything. This finds damaged files and those that were changed on the way, but not a release that was replaced on GitHub itself.

- **Another checksum:** the runner fails with `the download of the Actions runner has a wrong checksum`. If all of them do, look for a proxy that changes downloads. If only the copy from arvm's host is wrong, the instance downloads the runner itself instead.
- **No answer, or no checksum:** arvm installs the runner without the check, and logs a warning, but not for each runner. After no answer, it asks again when it needs a runner, at most every 5 minutes. GitHub allows 60 of these requests per hour and IP address.
- **Bases without the check:** a [base](#cloning-runners-from-a-base) that was built without it, or by a version of arvm before it, stays in use for all clones until it is older than `clone.base_max_age`. When arvm builds a base without the check, it logs a warning with the name of the base. To build it again at once, delete it with `orb delete <name>`. The next runner then waits for the new one.
- **32-bit ARM:** GitHub no longer has builds for it. Runners fail with `GitHub has no build of Actions runner 2.339.1 for armv7l`.

### Images that contain the runner

Without cloning, arvm installs the Actions runner in every new instance. To avoid that, add the runner to the image. arvm uses it if it has exactly the version that arvm would install, which is [`global.runner_version`](configuration.md#global) or the one that the arvm release pins. There is nothing to set. This section is about GitHub pools. For Gitea pools, see [Images](gitea.md#images).

arvm looks in the directory that it installs the runner into, which is `actions-runner` in the home of the [user that runs jobs](#the-user-that-runs-jobs), so `/home/runner/actions-runner` by default. With `instance.user: root`, it is `/home/runner/actions-runner` if `/home/runner` exists, and `/root/actions-runner` otherwise. The runner's [logs](http-api.md#runner-logs) say what it found:

| Runner in the image | What arvm does | Line in the logs |
|---|---|---|
| None | Downloads the wanted version | None |
| The wanted version | Uses it, and downloads and installs nothing | `Actions runner 2.339.1 is already installed` |
| Another version, older or newer | Replaces it with the wanted version | `Replacing Actions runner 2.338.0 with 2.339.1` |
| One that does not start | Replaces it with the wanted version | `Replacing an Actions runner that does not start with 2.339.1` |
| The wanted version, but without all of its files, for example since copying it was interrupted | Replaces it with the wanted version | `Replacing an incomplete Actions runner with 2.339.1` |

- **Outdated images:** they only make runners start slower. Each arvm release can pin another version, so rebuild the image after an update, and keep `curl`, `tar` and `sha256sum` in it. arvm deletes `bin` and `externals` of the old runner, and keeps everything else in its directory.
- **Same version:** to keep the image and arvm together, set `global.runner_version` to the version in the image. It applies to all GitHub pools. Update both from time to time, since GitHub stops sending jobs to [versions that are too old](configuration.md#old-runner-versions).
- **Packages:** run the runner's `installdependencies.sh` when you build the image. If the runner starts, arvm does not check whether all of its packages are there.
- **Architecture:** a runner for another architecture does not start, so arvm replaces it with the right one.
- **Official image:** `ghcr.io/actions/actions-runner` has its runner in `/home/runner` itself, where arvm does not look. Copy it to the right place, as below.
- **Fresh runner:** use one that was never registered and never ran a job, and do not run `config.sh` in the image. arvm registers each runner itself. Files such as `.env`, `_work` and `_diag` stay in the runner's directory and affect every job.
- **Trust:** arvm only checks the version that the runner reports and whether its main files exist, not what they contain. The checksum is only for downloads. Only use images that you trust.

Each backend needs an image in its own format:

| Type | How to add the runner |
|---|---|
| `docker` | With a [Dockerfile](#with-a-dockerfile). The image must run as root, and needs what [Nested containers](nested-containers.md) asks for. |
| `firecracker` | With the same lines in the Dockerfile of an [OCI image](firecracker.md#images), or by unpacking the runner into the ext4 file. |
| `incus-container`, `incus-vm`, `lxd` | By [publishing an instance](#with-incus-or-lxd) as an image. |
| `orbstack` | Not possible, since Orbstack does not support custom images. Use [cloning](#cloning-runners-from-a-base). A clone uses the runner of its base and installs nothing, so its logs have none of these lines. Only the logs of the runner that started the build of the base can have them. |

#### With a Dockerfile

Take the runner from the official image, so that Dependabot can update its version:

```dockerfile
FROM ghcr.io/actions/actions-runner:2.339.1 AS runner

# The image that the pool uses without this
FROM my-runner-image
RUN useradd --create-home --shell /bin/bash --uid 1001 runner
COPY --from=runner --chown=runner /home/runner /home/runner/actions-runner
RUN /home/runner/actions-runner/bin/installdependencies.sh
```

The `useradd` line, here and below, is for an image without a user or group `runner`, in which the ID 1001 is free. Leave it out if the image has a user `runner` with the home `/home/runner`.

#### With Incus or LXD

Start an instance, install the runner in it, and publish it as an image. For `incus-vm`, add `--vm` to the first command. Wait until the instance has a network before the second one:

```bash
incus launch images:ubuntu/24.04 runner-image
incus exec runner-image -- bash
```

In the instance, with `linux-arm64` instead of `linux-x64` on an ARM host:

```bash
apt-get update && apt-get install -y curl
useradd --create-home --shell /bin/bash --uid 1001 runner
mkdir -p /home/runner/actions-runner && cd /home/runner/actions-runner
curl -fsSL https://github.com/actions/runner/releases/download/v2.339.1/actions-runner-linux-x64-2.339.1.tar.gz | tar xz --no-same-owner
./bin/installdependencies.sh
chown -R runner: /home/runner/actions-runner
truncate -s 0 /etc/machine-id
exit
```

Without an empty `/etc/machine-id`, all runners would have the same machine ID. Then publish the image:

```bash
incus stop runner-image
incus publish runner-image --alias my-runner
incus delete runner-image
```

- The pool then has `image: my-runner`. If the backend has a `remote`, create and publish the instance there, and write `image: <remote>:my-runner`.
- If the backend has a `project`, add `--project <project>` to each command.
- For pools with [`user_data`](#installing-packages-with-cloud-init), start from `images:ubuntu/24.04/cloud`, which has cloud-init.
- LXD works in the same way with `lxc`, `ubuntu:24.04` as the image, which also has cloud-init, and `--vm` in the first command. Without a `remote`, write `image: local:my-runner`, since arvm takes names without a server from `images:`.

## Resource limits

A pool's `instance.cpus`, `instance.memory_mb` and `instance.disk_gb` limit what each runner can use. Without them, the backend's own defaults apply.

| Type | `cpus` and `memory_mb` | `disk_gb` |
|------|------------------------|-----------|
| `orbstack` | Yes, with Orbstack 2.2.0 or later | Yes, with Orbstack 2.2.0 or later |
| `incus-container` | Yes | Yes, if the [storage pool](#disk-size-on-incus-and-lxd) supports it |
| `incus-vm`, `lxd` | Yes | Yes |
| `docker` | Yes | No |
| `firecracker` | Yes | Yes, 10 by default |

### Choose limits

To choose limits, look at what earlier jobs used. The [job list](dashboard.md#jobs) of the dashboard, the [API](http-api.md#job-fields) and `arvmctl job list` show it for each job that has ended. Look at several jobs of a pool, and leave some room above the highest value.

| Number | Meaning |
|--------|---------|
| CPU time | The CPU time since the job began. The dashboard divides it by the duration of the job, which gives the average number of CPUs in use. For Gitea, it counts from the start of the runner, since gitea-runner has no process of its own for a job. An idle one uses about 2 seconds per hour. |
| Memory | The most memory in use at one time, without caches that the kernel can give back. |
| Disk | The most space in use at one time, apart from what was in use when the runner started. With Orbstack, it is how much larger all files are at the end of the job, so files that the job had deleted by then are missing. |

- The numbers are those of the whole instance: the runner, the job and its containers. For VMs, the memory includes the operating system.
- arvm measures in the instance, every 5 seconds. It can miss shorter peaks. The CPU time is read once more at the end. For a job that takes only a few seconds, it can be missing, and the memory can be that from before the job.
- With Orbstack, arvm adds up the sizes of all files, once when the runner starts and once at the end. The runner does not wait for that, so what a job writes in its first seconds can be missing. There is no number if it takes longer than 10 seconds, as with very many files. The machine is then deleted up to 10 seconds later.
- Docker and Incus containers have no number for the disk, since their file system can be one that they share with others.
- CPU time and memory are missing for containers on hosts with cgroup v1. For containers that use the cgroup namespace of the host, they are missing or those of the host.
- All numbers are missing if the instance no longer answers at the end, or if its image lacks `bash` or a tool such as `sleep`. The job runs anyway.
- If the machine of a failed job is [kept](configuration.md#keep-the-machine-of-a-failed-job), what happens in it after the job does not count.
- A job can change its own numbers, for example with `sudo`. Nothing in arvm depends on them.

### Processes killed for lack of memory

If a job fails without a clear reason, the kernel may have killed one of its processes for lack of memory. The [runner's logs](http-api.md#runner-logs) then have a line such as:

```text
[2026-12-18T23:10:28Z] [instance] 2 processes were killed for lack of memory. The pool's memory_mb is now 4096.
```

arvm only counts these processes and does not know the cause:

- **The limit of the runner:** raise `instance.memory_mb`. The line has the present value of the pool, which may differ from the one that the runner was created with.
- **A limit that the job set itself**, for example with `docker run --memory`.
- **The host has no free memory:** lower `max_runners`, or the `memory_mb` of the pools.

arvm reads the counter just before it deletes an instance. There is no line if the instance no longer answers, or if a container has no `/sys/fs/cgroup/memory.events`, as on hosts with cgroup v1.

### Disk size on Incus and LXD

arvm takes the root disk from the instance's profiles and changes its size, so the storage pool and other options set there still apply.

- The root disk must be named `root` in the profile, as it is in the default one. Otherwise runners fail to start while `disk_gb` is set.
- The disk must be large enough for the image. If it is not, creating the runner fails with an error that mentions `disk_gb`.
- Containers in a `dir` storage pool are only limited if the host's file system is ext4 or XFS with project quotas enabled. Otherwise Incus ignores the size, and arvm cannot detect that. Use a pool with another driver, such as `zfs` or `btrfs`. VMs are not affected.

### Disk and network speed

One job that writes or downloads a lot can slow down all others on the host, and everything else in your network. A pool can limit the speed of its runners:

```yaml
pools:
  - name: linux
    backend: incus
    labels: [self-hosted, linux, x64]
    instance:
      image: images:ubuntu/24.04
      disk_mb_per_second: 200
      network_mbit_per_second: 100
    max_runners: 4
    ephemeral: true
```

| Type | `disk_mb_per_second` | `network_mbit_per_second` |
|------|----------------------|---------------------------|
| `incus-vm` | Yes, with every storage pool | Yes |
| `lxd` | Yes, with every storage pool, from LXD 5.21 | Yes |
| `incus-container` | Yes, except with a `zfs` storage pool | Yes |
| `firecracker` | Yes | Yes |
| `docker`, `orbstack` | No | No |

- **The limits are for each runner.** Ten runners together can use ten times as much.
- **Both directions:** Incus and LXD allow the full speed for reading and for writing at the same time. Firecracker counts reading and writing together. The network has the full speed in each direction with all of them.
- **Units:** 1 MB is 1,000,000 bytes, and 1 Mbit is 1,000,000 bits, so 100 Mbit per second are 12.5 MB per second.
- **Bursts:** after a pause, Firecracker lets a runner use the amount of two seconds at once.
- **Names of the devices:** on Incus and LXD, the root disk must be named `root` and the network device `eth0`, as in the default profile. Otherwise creating a runner fails with an error that names the setting. With a [`network`](#networks-and-profiles), arvm creates `eth0`. If a profile has other disks, or a network device with another name, those are not limited.
- **Limits in profiles:** those of the pool replace the ones that a profile sets for the same device, even if these are lower.
- **Older versions of LXD:** before 5.21, such as 5.0 LTS, LXD accepts `disk_mb_per_second` for VMs, but does not apply it. arvm does not detect that.
- **Types of networks:** Incus and LXD can limit devices of the types `bridged`, `p2p` and `routed`, and Incus also `ovn`. With others, such as `macvlan`, creating a runner fails. A `network` that Incus or LXD does not manage becomes `macvlan`, unless it is a bridge.
- **Storage pools of Incus containers:** in a test with Incus 7.8 and Linux 7.0, the limit worked with `dir` on ext4, `btrfs` and `lvm`. With `zfs`, writing was not limited, although Incus accepts the setting. The same is likely for a `dir` pool on a ZFS file system, which arvm cannot detect. Use another storage pool, or VMs. If a storage pool is on several disks, the limit applies to each of them. What the host has in its memory is read without a limit, and some writes of the file system itself, such as its journal, can be outside the limit.

**The setup of a runner is limited too:** the Actions runner, Docker with `nested`, cloud-init and [`setup_script`](#preparing-images-and-tools). The Actions runner alone has about 145 MB on x64. If each runner downloads it, or gets it over the network from arvm as with Firecracker, that takes 12 seconds with 100 Mbit per second, 2 minutes with 10, and 20 minutes with 1. arvm stops the installation after 30 minutes, and gives `setup_script` another 30, so values below 10 are rarely useful. VMs also boot from the limited disk: in a test, a small Ubuntu VM on Incus was ready after 13 seconds with 1000 MB per second, 22 with 10, and 73 with 2. arvm waits up to five minutes for that. An error about such a time limit names the speed that the pool sets. On Incus and LXD, a runner that arvm [copies from its own host](#downloads-of-the-runner) does not count towards the network limit. To need no transfer at all, use an [image that contains the runner](#images-that-contain-the-runner).

[Bases](#cloning-runners-from-a-base) are not affected, since only Orbstack has them, and it ignores both settings.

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
- Only root and the user that runs arvm should be able to write to the file and its directory, since cloud-init runs its commands as root in the instances.
- arvm refuses to start if it cannot read the file or if it is not a regular file, and reads it again for each runner. With cloning, a changed file leads to a new base.
- Incus and LXD refuse files that are too large, at about 7 MB, or less if the file has many line breaks, quotes, or the characters `<`, `>` and `&`. arvm then does not start either.

The image must contain cloud-init. Otherwise runners fail with an error that says so:

| Type | Images with cloud-init |
|------|------------------------|
| `orbstack` | Orbstack's Ubuntu images |
| `incus-container`, `incus-vm` | On the `images:` server, only the variants that end in `/cloud`, such as `images:ubuntu/24.04/cloud` |
| `lxd` | All images on the `ubuntu:` server from 22.04 on, and the variants on `images:` that end in `/cloud` |
| `firecracker` | Your own, see [Firecracker](firecracker.md#cloud-init) |
| `docker` | Not supported, since containers do not run cloud-init. arvm logs a warning at startup. Build an image with the packages, or use a [setup script](#preparing-images-and-tools). |

## Preparing images and tools

Jobs often need the same container images and tools. Set a pool's `instance.setup_script` to the path of a script on the machine that runs arvm, to have them ready before a job starts. arvm runs it in the instance as root, after Docker and the runner are installed:

```yaml
pools:
  - name: linux-arm64
    backend: orbstack-local
    labels: [self-hosted, linux, arm64]
    instance:
      image: ubuntu:24.04
      arch: arm64
      nested: true
      setup_script: /etc/arvm/setup.sh
    max_runners: 4
    ephemeral: true
```

For example, this script pulls two images and adds a version of Node.js, which `actions/setup-node` then uses without downloading it:

```bash
#!/bin/bash
set -e
docker pull node:24
docker pull postgres:18
NODE=/opt/hostedtoolcache/node/24.4.0/arm64
mkdir -p "$NODE"
curl -fsSL https://nodejs.org/dist/v24.4.0/node-v24.4.0-linux-arm64.tar.gz | tar xz --strip-components=1 -C "$NODE"
touch "$NODE.complete"
```

**Everything that the script writes stays in the base, and every job can read it.** That includes the login that `docker login` saves. Do not put secrets into the script, and end it with `docker logout` if it logs in.

**Everyone who can read the runner's logs can also see what the script prints.** It must not print secrets, for example through `set -x`.

Only root and the user that runs arvm should be able to write to the script and its directory, since arvm runs it as root in the instances.

- **When it runs:** with [cloning](#cloning-runners-from-a-base), once for each base, and never in a clone. On the other backends, it runs for every runner and adds its whole time to each of them. Use an image there that already has the tools.
- **Order:** [`user_data`](#installing-packages-with-cloud-init), Docker, the runner, and then the script. Use `user_data` for what has to happen while the machine boots, such as packages and mirrors, and the script for what needs Docker. A pool can have both. The script also works with `docker` backends, which have no cloud-init.
- **Docker:** set `nested: true` if the script uses Docker, also if the image already contains it. arvm then waits until Docker answers before it runs the script. It does not wait on `docker` backends. With Sysbox, the Docker of the image already runs by then. With Kata Containers, Docker never runs, so a script that uses it fails.
- **The script:** its first line chooses the interpreter, such as `#!/bin/bash`. It gets no arguments and an empty standard input. arvm deletes its copy afterwards.
- **Failures:** if the script ends with an exit code other than 0, or takes longer than 30 minutes, the base or the runner fails. The error has the end of its output. Start the script with `set -e`, so that it does not go on after an error. Its other output is in the [logs](http-api.md#runner-logs) of the runner that it ran for, or that waited for the base and started its build. If arvm rebuilds an old base in the background, the output is only in arvm's own log.
- **Background processes:** redirect their output, as in `command >/dev/null 2>&1 &`. Otherwise the script may not end before the time limit, for example on Firecracker.
- **Changes:** arvm reads the file again for each base or runner. With cloning, changed contents lead to a new base for the next runner. arvm refuses to start if it cannot read the file, if it is not a regular file of at most 1 MiB, if its first line does not start with `#!`, or if that line has a Windows line ending.
- **Disk space:** what the script leaves in a base takes space on your Mac once, and [does not count](#cloning-runners-from-a-base) towards the `disk_gb` of the clones. Without cloning, it takes space for each runner and counts towards its `disk_gb`.
- **Files for jobs:** jobs run as [another user](#the-user-that-runs-jobs), so put files for them into `/home/runner` and not into `/root`. arvm gives what the script leaves there to that user, and also what is in `/opt/hostedtoolcache`.

### Variables and the tool cache

To set variables for the jobs of a pool, use [`instance.env`](configuration.md#variables-and-hooks). They replace those that are described here.

The runner and its jobs also get the variables in the instance's `/etc/environment`, in every pool. The script, `user_data` and the image can add some there:

- arvm reads lines such as `JAVA_HOME=/opt/java`, also with `export` in front or with quotes around the value. It skips all other lines, and does not expand anything such as `$HOME`.
- They replace variables that the instance already has. In `PATH`, arvm only adds the directories that are missing, in front of the others.
- Names that bash sets itself, such as `UID`, `PWD` or `RANDOM`, are skipped, and so are those that start with `ACTIONS_RUNNER_INPUT_`.
- `HOME`, `USER`, `LOGNAME` and `SHELL` always have the values of the [user that runs jobs](#the-user-that-runs-jobs), unless that is root. For other users, arvm removes `XDG_RUNTIME_DIR` and `DBUS_SESSION_BUS_ADDRESS` if the instance sets them to root's session in `/run/user/0`, which these users cannot open. Values in the file are kept.

Actions such as `actions/setup-node` look for tools in the tool cache. It is `/opt/hostedtoolcache`, as on GitHub's own runners, and arvm creates it if necessary. A tool has the directory `<tool>/<version>/<architecture>` there, with an empty file `<architecture>.complete` next to it. Three things choose another directory:

- One of the variables `RUNNER_TOOL_CACHE`, `RUNNER_TOOLSDIRECTORY` and `AGENT_TOOLSDIRECTORY`, in this order. They can also be in `instance.env`. A [base](#cloning-runners-from-a-base) is built without these, so they do not help if `/opt/hostedtoolcache` in the image belongs to another user.
- One of them in the file `.env` in the runner's directory. It replaces the variable of the instance with the same name.
- An existing `_work/_tool` in the runner's directory, which the runner then uses.

Gitea's runner works in the same way, but only the variables choose another directory.

If the chosen directory does not exist, the user that runs jobs must be able to create it, since runners do that for each job. Otherwise the runner fails with an error that says so and has the path. arvm creates `/opt/hostedtoolcache` itself, also if one of the variables names it.

## The user that runs jobs

Jobs run as the user `runner`, as on GitHub's own Ubuntu runners. The user can use `sudo` without a password, and Docker without `sudo`. Set `instance.user` of a pool to choose another user, or to `root` to run jobs as root:

```yaml
pools:
  - name: linux-x64
    backend: incus-vms
    labels: [self-hosted, linux, x64]
    instance:
      image: images:ubuntu/24.04
      user: root
    max_runners: 4
    ephemeral: true
```

**This is not a security feature.** A user with `sudo` can do everything that root can. What a job can reach outside of its instance depends on the [backend](#choosing-a-backend).

Only the runner and its jobs run as this user. arvm still prepares the instance as root, including [`user_data`](#installing-packages-with-cloud-init) and the [setup script](#preparing-images-and-tools). For each new instance, or only once for a [base](#cloning-runners-from-a-base), it does the following:

- **User:** if the image does not have the user, arvm creates it with a home below `/home`, `bash`, and the ID 1001 or the next free one. A user of the image is used as it is, but must have an ID of at least 1000 and a home directly below `/home`. Otherwise the runner fails, since changing the owner of its files could damage the system.
- **sudo:** arvm writes `/etc/sudoers.d/arvm`. If `sudo` or `setpriv` is missing, it installs the package `sudo` or `util-linux` with `apt-get` or `dnf`. This needs the internet and takes some seconds.
- **Docker:** if the group `docker` exists, the user becomes a member, also if the setup script installs Docker. With [`nested`](nested-containers.md), the runner fails if there is Docker but no such group.
- **Files:** the runner is in `actions-runner` in the user's home, or in `gitea-runner` for Gitea. arvm gives this directory to the user, as well as everything in the home and in `/opt/hostedtoolcache` that belongs to root. It does not follow links or enter other file systems. Files that already have the right owner are not touched, so preparing them in the image saves time and disk space.

### What images need

Images need `bash`, `useradd` and `usermod`, and should contain `sudo` and `setpriv`. Ubuntu and Debian have `setpriv`, but not always `sudo`:

| Type | What to know |
|---|---|
| `orbstack` | Nothing to prepare. |
| `incus-container`, `incus-vm` | `images:ubuntu/...` and `images:debian/...` contain `sudo`. |
| `lxd` | The images on the `ubuntu:` server contain `sudo`. |
| `docker` | Plain images such as `ubuntu:24.04` and `debian:13` have no `sudo`, so add it in your Dockerfile. `nestybox/ubuntu-jammy-systemd-docker` contains it. The image itself must run as root, without a `USER` line for another user. |
| `firecracker` | The [example](firecracker.md#images) contains `sudo`. Add it to an ext4 image of your own. |

### Moving from root

Before, all jobs ran as root. These things can break, unless you set `user: root`:

- Steps that need root, such as `apt-get install`, `systemctl`, `mount`, or writing to `/etc` and `/usr/local/bin`. Add `sudo`, as for GitHub's runners. The same applies to programs that open a port below 1024.
- `sudo` clears most variables. Use `sudo NAME="$NAME" command` for those that a command needs.
- Files in `/root` that an image, `user_data` or a setup script prepared, such as `.docker/config.json`, `.ssh`, `.npmrc` or caches. Jobs look in `/home/runner`.
- Paths such as `/root/actions-runner/_work` in workflows.
- Links in place of `/home/runner`, the runner's directory in it, or `/opt/hostedtoolcache`. arvm does not follow links when it changes owners, since they can point to anything. If the user cannot write to the target, runners fail. Give the target to the user in the image or with `user_data`. If the runner's directory is a link to a directory of the user, the user also gets everything that is written or changed there while arvm prepares the instance, but nothing that was there before. Runners also fail if the user cannot write to an existing `_diag` or `_work` in the directory of GitHub's runner.
- A runner in `/root/actions-runner` of an image is no longer used, so arvm downloads one for each instance. Move it to `/home/runner/actions-runner`.
- A tool cache of root in another directory than `/opt/hostedtoolcache`. Jobs can read it, but not add to it.
- Files that a `container:` job or `sudo` creates in the workspace belong to root, so later steps need `sudo` to change them.

Runners now fail with these images:

- Images without `sudo` or `setpriv` where arvm cannot install them, since there is neither `apt-get` nor `dnf`, or no internet.
- Images whose user `runner` has an ID below 1000, as `useradd --system` creates it, or a home that is not directly below `/home`.
- Images with Docker but without a group `docker`, with `nested: true`.
- Images in which the home of the user, the runner's directory in it or `/opt/hostedtoolcache` belongs to another normal user, so that the user cannot write there. The same applies to `_diag` and `_work` if the runner's directory or one of them is a link. `/opt/hostedtoolcache` does not matter if the image [chooses another tool cache](#variables-and-the-tool-cache).
- Images that choose a tool cache that does not exist and that the user cannot create.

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

- **First runner:** if there is no base, the first runner waits until arvm has built one. That takes as long as setting up a runner without cloning, plus a few seconds. Other runners that need the same base wait too. A build may take 30 minutes, or 60 with a [`setup_script`](#preparing-images-and-tools). If it fails, so do the runners that wait for it. It also fails if the `user_data` or `setup_script` file changes while the base is built, or if Docker does not start with `nested`.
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
| `isolate_network` | Same as `isolated` | Runners also cannot connect to servers that run directly on your Mac, or to other Orbstack machines. They can still reach Docker containers, see below. They keep internet access. Needs `isolated`. |

Backend settings are strings, so TOML and JSON configuration files need quotes around the value: `"false"`. YAML does not.

**Network isolation does not cover Docker containers** in Orbstack. Runners can connect to them at the containers' own addresses, also if no port is published. So do not run containers that need no login on the same Mac, if jobs should not reach them.

With `isolate_network: "false"` or `isolated: "false"`, jobs can also reach servers that only listen on the Mac's `localhost`, such as arvm's API. Containers of a `docker` backend on a Mac can too. On a Mac, the API [needs a token by default](http-api.md#jobs-on-a-mac) with most backends.

arvm passes none of its own environment on to the machines, except for the language and the type of the terminal. [Proxy variables](#proxy-on-orbstack) and those that `ORBENV` or `WSLENV` name do not get there either.

Docker still works inside isolated runners, with [`nested: true`](nested-containers.md).

All Orbstack machines share one Linux kernel, even isolated ones, so a kernel exploit in a job can still escape. Do not use this backend for code you do not trust. See [Orbstack's security model](https://docs.orbstack.dev/machines/isolated).

### Proxy on Orbstack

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

## Networks and profiles

On Incus and LXD, a pool can use a network and profiles of its own, for example to give its runners a GPU:

```yaml
pools:
  - name: gpu
    backend: incus
    labels: [self-hosted, linux, gpu]
    instance:
      image: images:ubuntu/24.04
      profiles: [default, gpu]
      network: runners
    max_runners: 1
    ephemeral: true
```

arvm does not create them. They must be available in the backend's `project` on its `remote`:

```bash
incus network create runners
incus profile create gpu
incus profile device add gpu gpu0 gpu
```

With the profile `gpu`, every job of the pool can use the GPU of the host directly.

- **`profiles` replace the default profile.** Later ones override earlier ones. Together they must have a root disk, which is named `root` if the pool sets `disk_gb` or `disk_mb_per_second`, so most lists start with `default`.
- **`network` replaces the device `eth0`** of the profiles. If their network device has another name, the instance gets two, and `network_mbit_per_second` only limits `eth0`.
- **Which value wins:** the pool's own limits, its `user_data` and what `nested` sets win over a profile. Everything else comes from the profile. The backend's `settings` win over both.
- **A profile can weaken the isolation** of its runners, for example with a privileged container, with nesting although the pool does not set `nested`, or with devices and folders of the host. arvm does not check what is in a profile, so only use those that you know. You can force a value for all pools of a backend in its `settings`, such as `security.privileged: "false"`.
- **A network decides what jobs can reach,** and arvm does not check that either. `network` can also be a network interface or a bridge of the host. The runners can then be in your own network, where jobs can reach your other machines.
- **Another project** needs another backend with that `project`.

If a network or profile is missing, creating a runner fails with the message of the tool. [`arvm doctor`](command-reference.md#check-the-setup) finds that before. For Docker, see [its networks and limits](nested-containers.md#network-and-limits-of-docker-containers).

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
- Each entry in `settings` is passed to `incus launch` as `-c key=value`. A setting overrides the config that arvm sets itself, such as `limits.cpu` from `cpus`, `limits.memory` from `memory_mb`, `security.nesting` from `nested` and `cloud-init.user-data` from `user_data`. Only `user.arvm.server` cannot be set, since arvm [marks its instances](architecture.md#when-arvm-forgets-an-instance) with it.
- `remote` selects an Incus remote. See [Multiple hosts](multiple-hosts.md).
- `disk_gb` sets the size of the root disk. See [Disk size on Incus and LXD](#disk-size-on-incus-and-lxd).
- `disk_mb_per_second` and `network_mbit_per_second` limit the speed of each runner. See [Disk and network speed](#disk-and-network-speed).
- `network` and `profiles` select a network and profiles for a pool. See [Networks and profiles](#networks-and-profiles).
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
- `disk_mb_per_second` and `network_mbit_per_second` limit the speed of each runner. See [Disk and network speed](#disk-and-network-speed).
- `network` and `profiles` select a network and profiles for a pool. See [Networks and profiles](#networks-and-profiles).
- `user_data` needs an image with cloud-init. See [Installing packages with cloud-init](#installing-packages-with-cloud-init).
- Each entry in `settings` is passed to `lxc launch` as `-c key=value`. A setting overrides the config that arvm sets itself, such as `limits.cpu` from `cpus`, `limits.memory` from `memory_mb` and `cloud-init.user-data` from `user_data`. Only `user.arvm.server` cannot be set, since arvm [marks its instances](architecture.md#when-arvm-forgets-an-instance) with it.

## When an instance is ready

arvm waits up to five minutes for an instance before it installs the runner. Starting earlier can fail, because an instance accepts commands before its network works. With [`user_data`](#installing-packages-with-cloud-init), it first waits up to 15 minutes for cloud-init. For [clones](#cloning-runners-from-a-base), these waits apply to the base. With `nested`, arvm also waits up to two minutes after the installation for the Docker daemon to respond, both in the base and in each clone. A runner whose Docker does not start in time fails.

- Incus and LXD instances with systemd are ready once `systemctl is-system-running` reports `running` or `degraded`. Services that start slowly delay every runner, so disable the ones you do not need in the image.
- Docker containers whose image includes Docker are ready once the inner Docker daemon responds. If the image does not include it, arvm does not wait for the Docker that `nested` installs, since it [may never start](nested-containers.md#docker-with-kata-containers).
- Other instances are ready as soon as they can run commands.

Without `nested`, arvm does not check whether Docker runs, even if the image has it, except on the `docker` backend. Set `nested: true` if your jobs need Docker from the start.

After the installation in a GitHub pool, arvm checks that the Actions runner starts. If it does not, for example because a library is missing, the setup fails with `the Actions runner does not start in this image` and the runner's output. arvm installs the libraries on the distributions that the runner's own script knows. On others, the image must have them. This check does not notice every missing library, such as OpenSSL. A runner that lacks one starts, but fails with an error that it [did not connect to GitHub](architecture.md#runners-that-do-not-connect).

## See also

- [Nested containers](nested-containers.md) - the Docker backend, and Docker inside runners
- [Firecracker](firecracker.md) - host setup and images for microVMs
- [Multiple hosts](multiple-hosts.md) - using `remote`
- [Configuration](configuration.md#backends) - all backend and pool settings
