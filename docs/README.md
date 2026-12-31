# Documentation

Complete documentation for arvm, a runner orchestrator for GitHub Actions and Gitea Actions on VM and container backends.

These docs assume you are comfortable with GitHub Actions workflows and the Linux command line, but new to running self-hosted runners at scale.

## Getting started

- [Getting started](getting-started.md) - why arvm, installation, and your first job

## Reference

- [Command reference](command-reference.md) - all `arvm` and `arvmctl` commands, flags and arguments

## Guides

- [Configuration](configuration.md) - every setting in the configuration file, with defaults
- [Gitea](gitea.md) - running the jobs of a self-hosted Gitea server
- [Workflows](workflows.md) - switching to GitHub's runners when arvm is off, and public repositories
- [Backends](backends.md) - choosing where runners run, with images, limits and tools
- [Orbstack](orbstack.md) - runners as Linux machines on a Mac, and cloning them from a base
- [Incus](incus.md) - runners in Incus containers or VMs
- [LXD](lxd.md) - runners in LXD VMs
- [Docker](docker.md) - runners in containers with Sysbox or Kata Containers
- [Firecracker](firecracker.md) - running each runner in a Firecracker microVM
- [Multiple hosts](multiple-hosts.md) - spreading runners over several machines
- [Nested containers](nested-containers.md) - running Docker inside runners, and a registry mirror
- [Running as a service](systemd.md) - keeping arvm running with systemd
- [Messages about problems](notifications.md) - a message to a chat when runners fail or GitHub does not answer
- [HTTP API](http-api.md) - endpoints, authentication, runner logs and metrics
- [Web dashboard](dashboard.md) - managing arvm from a browser
- [Architecture](architecture.md) - how a queued job becomes a runner, and how runners are cleaned up
- [Development](development.md) - building, testing, linting and releasing arvm
