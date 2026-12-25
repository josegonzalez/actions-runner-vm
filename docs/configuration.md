# Configuration

arvm reads one file, given with `--config`. Its extension selects the format: `.yaml`, `.yml`, `.toml` or `.json`. The setting names are the same in all three, and these docs use YAML.

arvm reads the file once, at startup, so restart it after a change. Unknown settings are ignored without an error, so check the spelling if one seems to have no effect.

```bash
arvmctl config validate config.yaml
```

[`configs/config.example.yaml`](../configs/config.example.yaml) is a commented example that covers most settings.

## Global

These limits protect the machine as a whole. Each pool also has its own limit, but the sum of those may be more than the host can take.

```yaml
global:
  log_level: info
  data_dir: /var/lib/arvm
  max_concurrent_runners: 50
```

| Setting | Default | Description |
|---------|---------|-------------|
| `log_level` | `info` | `trace`, `debug`, `info`, `warn` or `error`. |
| `data_dir` | `/var/lib/arvm` | Where arvm keeps its state. It must already exist and be writable. |
| `max_concurrent_runners` | `50` | Maximum runners across all pools. Jobs above the limit wait on GitHub. |
| `dispatch_concurrency` | `50` | How many runners are provisioned at once. Lower it if many instances booting together overload the host. |
| `runner_version` | Pinned per release | The [Actions runner](https://github.com/actions/runner/releases) version to install, such as `2.339.1`. GitHub stops sending jobs to versions that are too old, so prefer updating arvm over pinning this for long. |

## GitHub

This section says who arvm signs in as and where its runners are registered. See [Create a GitHub App](getting-started.md#create-a-github-app) for the credentials.

```yaml
github:
  app_id: 123456
  installation_id: 78901234
  private_key_path: /etc/arvm/github-app.pem
  scope:
    type: organization
    name: my-org
```

| Setting | Default | Description |
|---------|---------|-------------|
| `app_id` | Required | The GitHub App's ID. |
| `installation_id` | Required | The ID of the app's installation on your organization or repository. |
| `private_key_path` | | Path to the app's private key in PEM format. Either this or `private_key` is required. |
| `private_key` | | The key itself. It takes precedence over `private_key_path`, and makes the whole file a secret. |
| `scope.type` | Required | `organization` or `repository`. |
| `scope.name` | Required | The organization's name, or `owner/repo`. |
| `api_url` | github.com | API address of a GitHub Enterprise Server, such as `https://github.mycompany.com/api/v3`. |
| `scale_set_prefix` | `arvm` | Start of the names of the [scale sets](architecture.md#scale-sets) arvm creates. |

**Several arvm servers:** give each server in the same scope its own `scale_set_prefix`. With the same prefix and labels they use the same scale set, which only accepts one connection, and all but one server receive no jobs.

**GitHub Enterprise Server:** pools with more than one label need version 3.18 or later. Versions 3.18 to 3.20 also need a [feature flag](https://github.com/actions/scaleset#github-enterprise-server).

## Backends

A backend is a place where instances are created. Define one per host or cluster.

```yaml
backends:
  - name: pi1
    type: incus-container
    remote: pi1
```

| Setting | Default | Description |
|---------|---------|-------------|
| `name` | Required | Unique name that pools refer to. |
| `type` | Required | `orbstack`, `incus-vm`, `incus-container`, `lxd`, `docker` or `firecracker`. |
| `remote` | Local host | Where to connect to. An Incus or LXD remote, or a Docker host such as `ssh://pi@pi1`. |
| `project` | None | Incus or LXD project. |
| `settings` | None | Options that depend on the type. See [Backends](backends.md). |

## Pools

A pool is a kind of runner: its labels, its image and how many may run.

```yaml
pools:
  - name: linux-runners
    backend: orbstack-local
    labels: [self-hosted, linux, x64]
    instance:
      image: ubuntu:22.04
    max_runners: 10
    min_runners: 1
    ephemeral: true
```

| Setting | Default | Description |
|---------|---------|-------------|
| `name` | Required | Unique name. It becomes part of runner and instance names, so its backend limits it. See [Pool names](#pool-names). |
| `backend` | Required | Name of the backend to use. |
| `labels` | Required | Labels that jobs can ask for. Pools with the same labels [share jobs](multiple-hosts.md). |
| `max_runners` | `10` | Maximum runners in the pool. |
| `min_runners` | `0` | Runners kept waiting for a job, so that it starts without delay. They count towards `max_runners`. |
| `ephemeral` | `false` | Has no effect other than a warning at startup unless it is `true`. Runners are always deleted after one job. |
| `instance.image` | Required | Image to create instances from. Its format depends on the backend. |
| `instance.arch` | `amd64` | Architecture. Only Orbstack uses it. |
| `instance.cpus` | Backend default | Number of CPUs. |
| `instance.memory_mb` | Backend default | Memory in MB. |
| `instance.disk_gb` | Backend default | Disk size in GB. Docker ignores it. See [Resource limits](backends.md#resource-limits). |
| `instance.user_data` | None | Path of a cloud-init file that sets up each runner. The image must contain cloud-init. Docker ignores it. See [Installing packages with cloud-init](backends.md#installing-packages-with-cloud-init). |
| `instance.nested` | `false` | Install Docker in the instance. See [Nested containers](nested-containers.md). |

arvm logs a warning at startup for each pool that sets an instance setting its backend ignores.

### Pool names

Each runner is named `arvm-<pool>-<id>`, where `<id>` is 8 characters, and its instance and hostname take the same name. A pool name therefore adds 14 characters to reach the instance name limit of its backend. arvm refuses to start when a pool name breaks the rule of its backend, and names the pool, the backend and the rule in the error.

| Backend type | Allowed characters | Longest pool name |
|--------------|--------------------|-------------------|
| `incus-vm`, `incus-container`, `lxd` | Letters, digits and `-` | 49 |
| `docker` | Letters, digits, `_`, `.` and `-` | 50 |
| `orbstack` | Letters, digits, `.` and `-` | 49 |
| `firecracker` | Lowercase letters, digits and `-` | 49 |

A pool name can never contain `/` or be `.` or `..`, since the [HTTP API](http-api.md) takes pool names in its paths. Since runner names start with `arvm-` and end with the id, a pool name may start with a digit or `-` and end with `-`.

## API

The [HTTP API](http-api.md) is how `arvmctl` reaches the server. The same address can serve the [web dashboard](dashboard.md).

```yaml
api:
  listen: 127.0.0.1:8443
  auth:
    mode: optional
  tls:
    enabled: true
    cert_file: /etc/arvm/server.crt
    key_file: /etc/arvm/server.key
  dashboard:
    enabled: true
```

| Setting | Default | Description |
|---------|---------|-------------|
| `listen` | `127.0.0.1:8443` | Address and port. Read about [authentication](http-api.md#authentication) before using anything but localhost. |
| `auth.mode` | `optional` | When requests need a token: `none`, `optional` or `required`. Only `required` [protects the API](http-api.md#authentication). Create a token before you use it. |
| `tls.enabled` | `false` | Serve HTTPS. Without it, tokens can be read on the network. |
| `tls.cert_file`, `tls.key_file` | None | Certificate and key, needed when TLS is enabled. |
| `dashboard.enabled` | `false` | Serve the [web dashboard](dashboard.md) at `/`. It follows `auth.mode` and token scopes like the API. |

## Storage

arvm remembers runners and jobs in an SQLite database, so that it can clean up after a restart.

```yaml
database:
  path: /var/lib/arvm/state.db

logging:
  runner_logs:
    retention_days: 7
  job_history:
    retention_days: 30
```

| Setting | Default | Description |
|---------|---------|-------------|
| `database.path` | `<data_dir>/state.db` | Path of the database. |
| `logging.runner_logs.retention_days` | `7` | Days to keep the [logs of runners](http-api.md#runner-logs). |
| `logging.job_history.retention_days` | `30` | Days to keep completed jobs, and events such as runner failures. |

arvm deletes older data when it starts, and then every hour. `0` means the default, and negative values are rejected.

- A job whose completion arvm missed is deleted once its runner is gone and it started longer ago than the job history retention, but at least five days ago. That is how long GitHub lets a job run.
- The database file does not shrink when data is deleted, but SQLite reuses the space. To shrink it, stop arvm and run `sqlite3 /var/lib/arvm/state.db VACUUM`.

## See also

- [Getting started](getting-started.md) - a minimal configuration that runs a job
- [Backends](backends.md) - images and settings for each backend type
- [HTTP API](http-api.md#authentication) - what the authentication modes protect
