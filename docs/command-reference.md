# Command reference

arvm ships two programs. `arvm` is the server that creates runners, and `arvmctl` talks to a running server over its [HTTP API](http-api.md).

## arvm

Run `arvm` on the machine that has access to your backends.

| Command | Description |
|---------|-------------|
| `arvm serve` | Start the server. It runs in the foreground until it receives `SIGINT` or `SIGTERM`. |
| `arvm version` | Print the version, commit, build date and Go version. |
| `arvm completion <shell>` | Print a completion script for `bash`, `zsh`, `fish` or `powershell`. `arvmctl completion` does the same for `arvmctl`. |

| Flag | Default | Description |
|------|---------|-------------|
| `--config`, `-c` | None | Path to the configuration file. `serve` fails without it, because no location is searched by default. |
| `--version`, `-v` | | Same as `arvm version`. |
| `--help`, `-h` | | Show help for any command. |

```bash
arvm serve --config config.yaml
```

## arvmctl

`arvmctl` works from any machine that can reach the server. These flags apply to every command:

| Flag | Default | Description |
|------|---------|-------------|
| `--server`, `-s` | `http://localhost:8443` | Address of the server. Use `https://` if [TLS](configuration.md#api) is enabled. |
| `--token`, `-t` | None | Token sent as a `Bearer` header. Needed when `api.auth.mode` is `required`. |
| `--version`, `-v` | | Print the version. `arvmctl version` does the same. |
| `--help`, `-h` | | Show help for any command. |

Commands that read data print JSON.

### Runners

Use these to see what arvm has created and to remove a runner that is stuck.

| Command | Description |
|---------|-------------|
| `arvmctl runner list` | List runners. |
| `arvmctl runner logs <runner-id>` | Print a runner's stored logs. arvm does not store any yet, so the output is empty. |
| `arvmctl runner delete <runner-id>` | Delete a runner and its instance, even if it is running a job. |

| Flag | Command | Description |
|------|---------|-------------|
| `--pool`, `-p` | `runner list` | Only list runners of this pool. |
| `--state` | `runner list` | Only list runners in this [state](architecture.md#runner-states). |
| `--follow`, `-f` | `runner logs` | Intended to stream logs. |

```bash
arvmctl runner list
```

**Known issue:** `--pool`, `--state` and `--follow` fail with `404 Not Found`, because the client encodes the query string incorrectly. `runner list` also leaves the pool, backend and instance fields empty. The API itself returns them:

```bash
curl "http://localhost:8443/api/v1/runners?pool=linux-runners&state=idle"
```

### Pools

Disable a pool before maintenance on its host. No new runners are created in it, while its existing runners keep going. The setting is not saved, so every pool is enabled again when arvm restarts.

| Command | Description |
|---------|-------------|
| `arvmctl pool list` | List pools with their backend, labels and limit. |
| `arvmctl pool status <pool-name>` | Count a pool's idle, busy and pending runners. |
| `arvmctl pool enable <pool-name>` | Allow new runners in a pool. |
| `arvmctl pool disable <pool-name>` | Stop creating runners in a pool. |

```bash
arvmctl pool disable linux-runners
```

`enable` and `disable` report success even if the pool does not exist, so check the name with `pool list`.

### Jobs

| Command | Description |
|---------|-------------|
| `arvmctl job list` | List jobs that ran on arvm, newest first. |

| Flag | Default | Description |
|------|---------|-------------|
| `--since` | `24h` | How far back to look, as a Go duration such as `90m` or `168h`. Days such as `7d` are not accepted. |
| `--pool`, `-p` | None | Only list jobs of this pool. |

**Known issue:** `job list` always fails with `404 Not Found`, for the same reason as the runner filters. Use the API instead:

```bash
curl "http://localhost:8443/api/v1/jobs?since=168h"
```

### Configuration files

`arvmctl config validate <config-file>` checks a file without contacting the server. It finds missing or contradictory settings, but does not test credentials or backends.

```bash
arvmctl config validate config.yaml
```

### Tokens

`arvmctl token create` and `arvmctl token revoke <token-id>` exist, but are not implemented and always fail. `token create` accepts `--name`, `-n` and `--scope` (default `read`). See [authentication](http-api.md#authentication) for what this means for securing the API.

## See also

- [Configuration](configuration.md) - the file that `arvm serve` reads
- [HTTP API](http-api.md) - the endpoints behind `arvmctl`
- [Architecture](architecture.md#runner-states) - what each runner state means
