# Getting started

This guide takes you from nothing to a workflow job running on your own hardware. It uses Orbstack, the shortest path on a Mac. On Linux, pick another [backend](backends.md) and change two lines of the configuration.

## Why arvm

A self-hosted runner is a program that waits for GitHub Actions jobs and runs them on your machine.

Installing one by hand gives you a single long-lived runner. Files, processes and credentials left by one job are visible to the next, and one runner handles one job at a time. Actions Runner Controller solves both problems, but needs a Kubernetes cluster.

arvm creates a fresh VM or container for each job and deletes it afterwards, on a machine you already have. The cost is startup time: the instance has to boot and install the runner before the job begins. Keeping runners waiting with [`min_runners`](configuration.md#pools) avoids that delay, in exchange for idle instances.

## Installation

You need one of the supported [backends](backends.md). There are two programs: `arvm`, the server, and `arvmctl`, which manages it. The examples in these docs assume both are in your `PATH`.

### Release archives

Each [release](https://github.com/josegonzalez/actions-runner-vm/releases) has an archive for Linux and macOS, on amd64 and arm64. This downloads the latest one for a Mac with Apple silicon, using the [GitHub CLI](https://cli.github.com/):

```bash
mkdir arvm-release
cd arvm-release
gh release download --repo josegonzalez/actions-runner-vm --pattern '*_darwin_arm64.tar.gz'
tar -xzf actions-runner-vm_*_darwin_arm64.tar.gz
sudo mkdir -p /usr/local/bin
sudo install arvm arvmctl /usr/local/bin/
```

- Use `darwin_amd64` on an Intel Mac, and `linux_amd64` or `linux_arm64` on Linux.
- The archive also has an example configuration and the [systemd service file](systemd.md), in `configs`.
- To check that an archive was built by this repository's release workflow, run `gh attestation verify <archive> --repo josegonzalez/actions-runner-vm`.

### From source

You need Go 1.27.5 or later and `make`:

```bash
git clone https://github.com/josegonzalez/actions-runner-vm.git
cd actions-runner-vm
make build
```

This creates both programs in `./bin`. `make install` copies them to `$GOPATH/bin`, and needs the `GOPATH` environment variable to be set.

### ARM hosts

On an arm64 host such as a Raspberry Pi 4, use the `linux_arm64` archive. To build from source, build on the host itself or cross-compile:

```bash
GOOS=linux GOARCH=arm64 make build
```

- Use `arm64` instead of `x64` in pool labels and in `runs-on`.
- arvm installs the runner build that matches each instance's architecture.
- `incus-container` is the lightest backend. `incus-vm` and `lxd` need KVM, which needs a 64-bit kernel.

arvm also runs the jobs of a self-hosted Gitea server. For that, see [Gitea](gitea.md) instead of the next sections.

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

Create the data directory, since arvm does not create one that is set in the configuration, and check the file:

```bash
mkdir -p data
arvmctl config validate config.yaml
```

Example output:

```text
Configuration is valid
```

Then check everything that arvm needs, such as the GitHub App and the backend. This prints how to fix each problem that it finds:

```bash
arvm doctor --config config.yaml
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

## Run arvm without `--config`

arvm can also find its configuration by itself, so that you can start it from any directory. Put the file and the key in `~/.config/arvm`:

```bash
mkdir -p ~/.config/arvm
chmod 700 ~/.config/arvm
cp config.yaml private-key.pem ~/.config/arvm/
chmod 600 ~/.config/arvm/config.yaml ~/.config/arvm/private-key.pem
```

The `chmod` commands keep other users of the machine from reading the key. FileVault also protects it if someone gets the disk of the Mac. See [Apple's guide to FileVault](https://support.apple.com/guide/mac-help/protect-data-on-your-mac-with-filevault-mh11785/mac).

Then change two settings in `~/.config/arvm/config.yaml`:

- Remove `data_dir`. arvm then creates `~/.local/share/arvm` and keeps its state there. This is a new database, so create your API tokens again.
- Set `private_key_path` to an absolute path, such as `/Users/me/.config/arvm/private-key.pem`. A relative path depends on the directory that arvm starts in, and `~` is not expanded.

Start the server:

```bash
arvm serve
```

See [Where arvm looks for the file](configuration.md#where-arvm-looks-for-the-file) for the details.

## If the job stays queued

First [check the setup](command-reference.md#check-the-setup), which finds many of the reasons:

```bash
arvm doctor --config config.yaml
```

If it finds no problem, check these:

- **Labels:** every label in `runs-on` must be among the pool's `labels`.
- **Access:** a `Lost connection to the scale set` error in the arvm log can mean that the app lacks a permission or is not installed on the scope.
- **Provisioning:** a failed runner stays listed as `failed` for about five minutes, but its instance is deleted at once. The arvm log has the reason. [`arvmctl runner logs`](command-reference.md#runners) shows the output of its setup.
- **Runner group:** for organizations, the default runner group must allow the repository.
- **Disk space:** a backend with [`min_free_disk_gb`](orbstack.md#free-disk-space) gets no runners while less space is free. The arvm log says so.
- **arvm is off:** GitHub cancels queued jobs after 24 hours. See how to [switch to GitHub's runners](workflows.md#switch-to-githubs-runners-when-arvm-is-off).

## See also

- [Configuration](configuration.md) - every setting and its default
- [Backends](backends.md) - Linux alternatives to Orbstack
- [Running as a service](systemd.md) - keep arvm running after you log out
- [Architecture](architecture.md) - what happens between the job and the runner
