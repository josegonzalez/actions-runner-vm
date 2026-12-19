# Getting started

This guide takes you from nothing to a workflow job running on your own hardware. It uses Orbstack, the shortest path on a Mac. On Linux, pick another [backend](backends.md) and change two lines of the configuration.

## Why arvm

A self-hosted runner is a program that waits for GitHub Actions jobs and runs them on your machine.

Installing one by hand gives you a single long-lived runner. Files, processes and credentials left by one job are visible to the next, and one runner handles one job at a time. Actions Runner Controller solves both problems, but needs a Kubernetes cluster.

arvm creates a fresh VM or container for each job and deletes it afterwards, on a machine you already have. The cost is startup time: the instance has to boot and install the runner before the job begins. Keeping runners waiting with [`min_runners`](configuration.md#pools) avoids that delay, in exchange for idle instances.

## Installation

There are no prebuilt binaries yet, so build arvm from source. You need:

- Go 1.27.3 or later
- A C compiler, since the SQLite driver uses cgo
- One of the supported [backends](backends.md)

```bash
git clone https://github.com/josegonzalez/actions-runner-vm.git
cd actions-runner-vm
make build
```

This creates two programs in `./bin`: `arvm`, the server, and `arvmctl`, which manages it. `make install` copies both to `$GOPATH/bin`, and needs the `GOPATH` environment variable to be set. The examples in these docs assume both are in your `PATH`.

### ARM hosts

On an arm64 host such as a Raspberry Pi 4, build on the host itself or cross-compile with an aarch64 C toolchain. A plain `GOARCH=arm64` build is not enough because of cgo:

```bash
GOOS=linux GOARCH=arm64 CGO_ENABLED=1 CC=aarch64-linux-gnu-gcc make build
```

- Use `arm64` instead of `x64` in pool labels and in `runs-on`.
- arvm downloads the runner build that matches each instance's architecture.
- `incus-container` is the lightest backend. `incus-vm` and `lxd` need KVM, which needs a 64-bit kernel.

## Create a GitHub App

arvm signs in to GitHub as a GitHub App. An app has its own narrow permissions and is not tied to a person's account, unlike a personal access token.

1. Open your organization or user settings, then Developer settings, then GitHub Apps, and create a new app.
2. Give it these permissions:
   - Repository permissions: Actions (read and write), Administration (read and write), Metadata (read-only)
   - Organization permissions, for organization runners only: Self-hosted runners (read and write)
3. Generate a private key and download it.
4. Install the app on your organization or repository.
5. Note the App ID and the installation ID. The installation ID is the number at the end of the installation's settings URL.

## Write a configuration

A configuration names a backend, which creates instances, and a pool, which says what those instances look like and which labels they serve. Save this as `config.yaml`, with your own IDs, key path and scope:

```yaml
global:
  data_dir: ./data

github:
  app_id: 123456
  installation_id: 78901234
  private_key_path: ./private-key.pem
  scope:
    type: repository
    name: my-user/my-repo

backends:
  - name: orbstack-local
    type: orbstack

pools:
  - name: linux-runners
    backend: orbstack-local
    labels: [self-hosted, linux, x64]
    instance:
      image: ubuntu:22.04
    max_runners: 2
    ephemeral: true
```

Create the data directory, since arvm does not, and check the file:

```bash
mkdir -p data
arvmctl config validate config.yaml
```

Example output:

```text
Configuration is valid
```

## Run your first job

Start the server and leave it running:

```bash
arvm serve --config config.yaml
```

Wait for a log line that says `Listening for jobs`. Then add this workflow to the repository as `.github/workflows/arvm.yml` and start it from the Actions tab:

```yaml
name: arvm
on: workflow_dispatch

jobs:
  hello:
    runs-on: [self-hosted, linux, x64]
    steps:
      - run: echo "Running on $(hostname)"
```

In another terminal, watch the runner appear:

```bash
arvmctl pool status linux-runners
```

The job's log shows a hostname such as `arvm-linux-runners-7eff97b0`. arvm deletes that machine when the job ends.

## If the job stays queued

- **Labels:** every label in `runs-on` must be among the pool's `labels`.
- **Access:** a `Lost connection to the scale set` error in the arvm log can mean that the app lacks a permission or is not installed on the scope.
- **Provisioning:** a failed runner stays listed as `failed` for about five minutes, and the arvm log has the reason. [`arvmctl runner logs`](command-reference.md#runners) shows the output of its setup.
- **Runner group:** for organizations, the default runner group must allow the repository.

## See also

- [Configuration](configuration.md) - every setting and its default
- [Backends](backends.md) - Linux alternatives to Orbstack
- [Running as a service](systemd.md) - keep arvm running after you log out
- [Architecture](architecture.md) - what happens between the job and the runner
