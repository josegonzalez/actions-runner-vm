# HTTP API

The server has an HTTP API for monitoring and management. [`arvmctl`](command-reference.md#arvmctl) uses it, and it is the better choice for scripts and monitoring systems.

It listens on `127.0.0.1:8443` by default and uses plain HTTP, unless you enable [TLS](configuration.md#api).

```bash
curl http://localhost:8443/health
```

Example output:

```json
{"status":"ok","time":"2026-12-18T23:10:31Z"}
```

## Authentication

**Tokens are not verified yet.** arvm accepts any non-empty token, so no mode protects the API from someone who can reach it. Anyone with access can delete runners and stop pools.

Keep `listen` on localhost. For remote access, use an SSH tunnel or a reverse proxy that authenticates its users:

```bash
ssh -L 8443:localhost:8443 my-host
```

| Mode | What it does today |
|------|--------------------|
| `none` | Ignores tokens. It does not restrict the address, so `listen` still decides who can connect. |
| `optional` | Accepts requests with or without a token. This is the default. |
| `required` | Rejects requests without a token, but accepts any value. |

Tokens are sent as a header:

```bash
curl -H "Authorization: Bearer my-token" http://localhost:8443/api/v1/runners
```

`/health` never needs a token.

## Endpoints

| Method | Path | Description |
|--------|------|-------------|
| GET | `/health`, `/api/v1/health` | Check that the server responds. It does not check GitHub or the backends. |
| GET | `/api/v1/runners` | List runners. Filter with `pool` and `state`. |
| GET | `/api/v1/runners/{id}` | Get one runner, including why it failed. |
| GET | `/api/v1/runners/{id}/logs` | Get a runner's stored logs as text. Always empty for now. |
| DELETE | `/api/v1/runners/{id}` | Delete a runner and its instance. |
| GET | `/api/v1/pools` | List pools. |
| GET | `/api/v1/pools/{name}/status` | Count a pool's runners. |
| POST | `/api/v1/pools/{name}/enable` | Allow new runners in a pool. |
| POST | `/api/v1/pools/{name}/disable` | Stop creating runners in a pool. |
| GET | `/api/v1/jobs` | List jobs. Filter with `pool`, and with `since` as a duration such as `24h`, the default. |
| GET | `/api/v1/metrics` | Get current totals. |

- Deleting a runner and changing a pool return `204 No Content`.
- Errors are JSON, such as `{"error":"Runner not found"}`, except for authentication errors, which are text.
- Enabling or disabling a pool that does not exist also returns `204`.
- An invalid `since` is ignored, and the default is used.

## Find out why a runner failed

A failed runner is kept for about five minutes so that you can look at it. List the failed runners:

```bash
curl "http://localhost:8443/api/v1/runners?state=failed"
```

The reason is in each runner's `ErrorMessage`.

## Metrics

The metrics endpoint returns three totals, which is enough to see whether jobs are waiting:

```bash
curl http://localhost:8443/api/v1/metrics
```

Example output:

```json
{"active_jobs":2,"pools":1,"queue_size":3}
```

| Field | Description |
|-------|-------------|
| `active_jobs` | Jobs that are running. |
| `queue_size` | Jobs that GitHub has assigned to arvm and that wait for a runner. |
| `pools` | Number of configured pools. |

A `queue_size` that stays above zero means that the pools are full or that runners fail to start. The output is JSON, not the Prometheus format, so Prometheus cannot read it directly.

## See also

- [Command reference](command-reference.md) - the same operations from the command line
- [Configuration](configuration.md#api) - address, authentication mode and TLS
- [Architecture](architecture.md#runner-states) - what the states mean
