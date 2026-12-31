# Development

This page is for people who change arvm itself. You need Go 1.27.5 or later and `make`. The tests also need a C compiler on Linux, for race detection.

## Build and test

Run these before you open a pull request. CI runs the same tests and checks:

```bash
make build
make test
make vet
make lint
```

Unit tests use fakes for GitHub, Gitea and the backends, so they need no credentials and create no instances.

| Target | Description |
|--------|-------------|
| `make build` | Build `arvm` and `arvmctl` into `./bin`. |
| `make install` | Build, and copy both to `$GOPATH/bin`. |
| `make test` | Run unit tests with race detection and coverage. |
| `make test-verbose` | Same, with the output of each test. |
| `make test-integration` | Run the [integration tests](#integration-tests). |
| `make fmt` | Format the code. |
| `make vet` | Run `go vet`. |
| `make lint` | Run the [linter](#linter), which must be installed. |
| `make generate` | Update the [configuration schema](#configuration-schema). |
| `make clean` | Delete build output. |

## Linter

`make lint` runs [golangci-lint](https://golangci-lint.run/) and shows all findings. It checks the code for Linux, with the integration tests, as CI does. [Install](https://golangci-lint.run/docs/welcome/install/local/) the version named in `.github/golangci-lint/Dockerfile`, since others can have other findings. Dependabot updates that file, and CI takes the linter from its image.

An ignored error is a finding, except where `.golangci.yml` says why it does not matter. Return or log it if it can hide a failure, for example when a file is written. Otherwise assign it to `_`, and say why if the code does not show it.

## Integration tests

Unit tests cannot show whether a backend's command line tool or a Gitea server behaves as arvm expects. The integration tests create real instances to check that. They need Linux and use `sudo`.

The tests of each backend and of Gitea are skipped unless their variables are set, so you only need what you want to test. The [integration workflow](../.github/workflows/integration.yml) shows how CI installs each one. There are no integration tests for Orbstack. The test for Incus containers checks `disk_gb`, so the default profile must use a storage pool that [supports it](backends.md#disk-size-on-incus-and-lxd).

```bash
ARVM_IT_INCUS_IMAGE=images:ubuntu/24.04 \
ARVM_IT_INCUS_VM_IMAGE=images:ubuntu/24.04 \
ARVM_IT_INCUS_CLOUD_IMAGE=images:ubuntu/24.04/cloud \
ARVM_IT_INCUS_VM_CLOUD_IMAGE=images:ubuntu/24.04/cloud \
ARVM_IT_LXD_IMAGE=ubuntu:24.04 \
ARVM_IT_DOCKER_IMAGE=nestybox/ubuntu-jammy-systemd-docker \
make test-integration
```

`INTEGRATION_BACKENDS` limits which tests are built and run. The name for Gitea is `gitea`, and `user` is for the [user that runs jobs](#the-user-that-runs-jobs).

### Firecracker

Download Firecracker, a kernel and a root filesystem, and build the test images first:

```bash
sudo scripts/firecracker-test-assets.sh tmp/firecracker
docker build -t arvm-fc-test internal/backend/firecracker/testdata
docker build -t arvm-fc-cloud-init-test --target cloud-init internal/backend/firecracker/testdata
```

Then run the tests:

```bash
ARVM_FC_KERNEL=$PWD/tmp/firecracker/vmlinux \
ARVM_FC_ROOTFS=$PWD/tmp/firecracker/rootfs.ext4 \
ARVM_FC_BINARY=$PWD/tmp/firecracker/firecracker \
ARVM_FC_OCI_IMAGE=arvm-fc-test \
ARVM_FC_CLOUD_INIT_IMAGE=arvm-fc-cloud-init-test \
make test-integration INTEGRATION_BACKENDS=firecracker
```

### Kata Containers

The setup script installs Kata, changes `/etc/docker/daemon.json` after saving a copy next to it, and restarts Docker, so do not run it on a machine whose containers must keep running:

```bash
sudo scripts/kata-setup.sh
docker build -t arvm-kata-test internal/backend/docker/testdata
```

Then run the tests:

```bash
ARVM_IT_DOCKER_KATA_IMAGE=arvm-kata-test \
make test-integration INTEGRATION_BACKENDS=docker
```

### Gitea

This test runs a whole arvm server with a real Gitea server and Docker containers as instances. It needs neither KVM nor Sysbox, but the instances download gitea-runner. Build both images first:

```bash
docker build -t arvm-gitea-test internal/server/testdata/gitea
docker build -t arvm-gitea-runner-test internal/server/testdata/runner
```

Then run the test:

```bash
ARVM_IT_GITEA_IMAGE=arvm-gitea-test \
ARVM_IT_GITEA_RUNNER_IMAGE=arvm-gitea-runner-test \
make test-integration INTEGRATION_BACKENDS=gitea
```

The test publishes Gitea on a free port of the gateway of Docker's default bridge, so that the instances reach it at the same address as arvm. It removes the containers `arvm-it-server` and `arvm-it-gitea-*` at the start and at the end.

### Registry mirror

This test runs in the `docker-sysbox` job too. It needs Sysbox and the internet, and starts a [registry mirror](nested-containers.md#registry-mirror) and an instance as containers:

```bash
ARVM_IT_DOCKER_IMAGE=nestybox/ubuntu-jammy-systemd-docker \
make test-integration INTEGRATION_BACKENDS=user
```

### The user that runs jobs

This test runs the scripts that prepare an instance in containers, since they need root and real users. Some of the containers install packages, so it needs the internet:

```bash
docker build -t arvm-user-test internal/runner/testdata/user
ARVM_IT_USER_IMAGE=arvm-user-test make test-integration INTEGRATION_BACKENDS=user
```

## Configuration schema

The [JSON Schema](configuration.md#editor-support) of the configuration file is generated from the types in `internal/config` and the `Settings` of each backend. Run this after you add or change a setting, and commit both copies of `config.schema.json`:

```bash
make generate
```

- A field's comment becomes the setting's description.
- Its `jsonschema` tag says if it is required, and has its default, minimum and accepted values.
- Rules that need more than a tag are in `internal/config/genschema`.

The unit tests fail if the schema is out of date.

## Dashboard screenshots

The screenshots in [the dashboard page](dashboard.md) are in `docs/images/dashboard`. To take them again after changing the dashboard, run:

```bash
scripts/dashboard-screenshots/run.sh
```

It starts the dashboard with sample data, which needs no backend or GitHub App, and takes the screenshots with a headless Chromium through [Playwright](https://playwright.dev/). It needs Node.js, and downloads Playwright and Chromium the first time. The sample data is in `scripts/dashboard-screenshots/main.go`, and the pages it visits are in `shots.mjs` there.

## Actions runner version

arvm installs the version named in `internal/runner/version/Dockerfile`. That file is never built. It exists because Dependabot can update image tags, and checks this one every week. `internal/runner/version/gitea/Dockerfile` does the same for gitea-runner.

## Releasing

Releases are cut from `main` by the Release workflow: Actions → Release → Run workflow, choosing a patch, minor or major bump. It:

1. runs the tests
2. tags the tested commit with the next version, so a failed test run leaves no tag behind
3. builds the Linux and macOS archives with [GoReleaser](https://goreleaser.com/) and publishes the release, with the configuration schema
4. attests the archives and the schema

It does not run the integration tests. The integration workflow runs them for every push to `main`, so check that it passed first.

Release notes are grouped by pull request label. Add one to each pull request before the release: `enhancement` for features and `bug` for fixes. `documentation` and `internal` leave it out of the notes, and one without a label is listed under "Other changes". Dependabot labels its own pull requests.

To try the release build locally without publishing:

```bash
go run github.com/goreleaser/goreleaser/v2@v2.20.3 release --snapshot --clean
```

The results are in `dist/`.

## See also

- [Architecture](architecture.md) - how the parts fit together
- [Backends](backends.md) - what each backend needs
- [Getting started](getting-started.md#arm-hosts) - cross-compiling for ARM
