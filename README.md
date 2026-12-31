# actions-runner-vm

A GitHub Actions runner orchestrator for non-Kubernetes environments. Similar to Actions Runner Controller (ARC), but designed to work with VM and container backends: Orbstack, Incus, LXD, Docker and Firecracker. It can also run the jobs of a [self-hosted Gitea server](docs/gitea.md).

## Installation

Download the latest [release](https://github.com/josegonzalez/actions-runner-vm/releases) for your platform. Archives are named `linux_amd64`, `linux_arm64`, `darwin_amd64` and `darwin_arm64`:

```bash
gh release download --repo josegonzalez/actions-runner-vm --pattern '*_linux_amd64.tar.gz'
tar -xzf actions-runner-vm_*_linux_amd64.tar.gz arvm arvmctl
sudo install arvm arvmctl /usr/local/bin/
```

Or build from source, with Go 1.27.5 or later:

```bash
git clone https://github.com/josegonzalez/actions-runner-vm.git
cd actions-runner-vm
make build
```

See the [Getting started](docs/getting-started.md#installation) guide for requirements and other options.

Once installed, run the server with `arvm` and manage it with `arvmctl`. A source build puts both in `./bin`.

## Usage

Check a configuration file:

```bash
arvmctl config validate config.yaml
```

Start the server:

```bash
arvm serve --config config.yaml
```

Run a job on it by using a pool's labels in a workflow:

```yaml
jobs:
  build:
    runs-on: [self-hosted, linux, x64]
    steps:
      - run: echo "Running on arvm"
```

List the runners:

```bash
arvmctl runner list
```

Show how busy a pool is:

```bash
arvmctl pool status linux-runners
```

Stop creating runners in a pool:

```bash
arvmctl pool disable linux-runners
```

See the [command reference](docs/command-reference.md) for all flags and options.

## Documentation

- [Getting started](docs/getting-started.md) - why arvm, installation, and your first job
- [Command reference](docs/command-reference.md) - all `arvm` and `arvmctl` commands, flags and arguments
- [Configuration](docs/configuration.md) - every setting in the configuration file, with defaults
- [Gitea](docs/gitea.md) - running the jobs of a self-hosted Gitea server
- [Workflows](docs/workflows.md) - switching to GitHub's runners when arvm is off, and public repositories
- [Backends](docs/backends.md) - choosing where runners run, with images, limits and tools
- [Orbstack](docs/orbstack.md) - runners as Linux machines on a Mac, and cloning them from a base
- [Incus](docs/incus.md) - runners in Incus containers or VMs
- [LXD](docs/lxd.md) - runners in LXD VMs
- [Docker](docs/docker.md) - runners in containers with Sysbox or Kata Containers
- [Firecracker](docs/firecracker.md) - running each runner in a Firecracker microVM
- [Multiple hosts](docs/multiple-hosts.md) - spreading runners over several machines
- [Nested containers](docs/nested-containers.md) - running Docker inside runners, and a registry mirror
- [Running as a service](docs/systemd.md) - keeping arvm running with systemd
- [HTTP API](docs/http-api.md) - endpoints, authentication and metrics
- [Architecture](docs/architecture.md) - how a queued job becomes a runner, and how runners are cleaned up
- [Development](docs/development.md) - building, testing, linting and releasing arvm

## License

[MIT](LICENSE)
