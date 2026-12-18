# actions-runner-vm

A GitHub Actions runner orchestrator for non-Kubernetes environments. Similar to Actions Runner Controller (ARC), but designed to work with VM and container backends: Orbstack, Incus, LXD, Docker and Firecracker.

## Installation

Build from source with Go 1.27.3 or later and a C compiler:

```bash
git clone https://github.com/josegonzalez/actions-runner-vm.git
cd actions-runner-vm
make build
```

See the [Getting started](docs/getting-started.md#installation) guide for requirements and ARM hosts.

Once installed, run the server with `./bin/arvm` and manage it with `./bin/arvmctl`.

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
- [Backends](docs/backends.md) - choosing where runners run, and setting up Orbstack, Incus and LXD
- [Multiple hosts](docs/multiple-hosts.md) - spreading runners over several machines
- [Nested containers](docs/nested-containers.md) - running Docker inside runners with Incus, Sysbox or Kata Containers
- [Firecracker](docs/firecracker.md) - running each runner in a Firecracker microVM
- [Running as a service](docs/systemd.md) - keeping arvm running with systemd
- [HTTP API](docs/http-api.md) - endpoints, authentication and metrics
- [Architecture](docs/architecture.md) - how a queued job becomes a runner, and how runners are cleaned up
- [Development](docs/development.md) - building, testing and linting arvm

## License

[MIT](LICENSE)
