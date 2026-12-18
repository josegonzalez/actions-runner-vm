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

## Runner fields

`/api/v1/runners` returns a list of runners, and `/api/v1/runners/{id}` a single one. Example runner:

```json
{
  "id": "1f0c6f5e-7a53-4c0e-9b2e-3d1f4a5b6c7d",
  "name": "arvm-linux-runners-1f0c6f5e",
  "pool_id": "linux-runners",
  "backend_type": "orbstack",
  "instance_id": "arvm-linux-runners-1f0c6f5e",
  "github_runner_id": 42,
  "state": "busy",
  "current_job_id": 1001,
  "created_at": "2026-12-18T23:08:12Z",
  "updated_at": "2026-12-18T23:10:31Z"
}
```

| Field | Description |
|-------|-------------|
| `id` | ID of the runner in arvm, used in the paths above. |
| `name` | Name of the runner on GitHub. |
| `pool_id` | Name of its pool. |
| `backend_type` | Name of the backend that its instance runs on. |
| `instance_id` | Name of its instance in the backend. Left out until arvm starts to create it. |
| `github_runner_id` | ID of the runner on GitHub. Left out until it is registered. |
| `state` | One of the [runner states](architecture.md#runner-states). |
| `current_job_id` | The `github_job_id` of its job. Left out until it gets one. |
| `error_message` | Why the runner failed. Left out if it did not. |
| `created_at`, `updated_at` | When the runner was created and last changed. |

## Job fields

`/api/v1/jobs` returns a list of jobs, newest first. It is `[]` if there are none. Example job:

```json
{
  "id": 7,
  "github_job_id": 1001,
  "github_run_id": 2002,
  "runner_id": "1f0c6f5e-7a53-4c0e-9b2e-3d1f4a5b6c7d",
  "pool_id": "linux-runners",
  "repository": "my-org/my-repo",
  "workflow": "my-org/my-repo/.github/workflows/ci.yml@refs/heads/main",
  "job_name": "build",
  "labels": ["self-hosted", "linux"],
  "status": "completed",
  "result": "succeeded",
  "queued_at": "2026-12-18T23:08:10Z",
  "assigned_at": "2026-12-18T23:08:11Z",
  "started_at": "2026-12-18T23:10:31Z",
  "completed_at": "2026-12-18T23:14:02Z"
}
```

| Field | Description |
|-------|-------------|
| `id` | ID of the job in arvm. |
| `github_job_id` | ID that GitHub gave the job when it assigned it to arvm. |
| `github_run_id` | ID of the workflow run. |
| `runner_id` | The `id` of the runner that ran the job. |
| `pool_id` | Name of the runner's pool. |
| `repository` | Repository of the workflow, as `owner/name`. |
| `workflow` | Path and Git ref of the workflow file. |
| `job_name` | Name of the job. |
| `labels` | Labels that the job asked for. |
| `status` | `in_progress` or `completed`. |
| `result` | Result that GitHub reported, such as `succeeded`. Left out until the job completes. |
| `queued_at`, `assigned_at`, `started_at`, `completed_at` | When the job was queued, assigned to arvm, started and completed. |

Every job has `id`, `github_job_id`, `pool_id`, `status` and `queued_at`. The other fields are left out when they have no value, such as `completed_at` while the job runs.

## Find out why a runner failed

A failed runner is kept for about five minutes so that you can look at it. List the failed runners:

```bash
curl "http://localhost:8443/api/v1/runners?state=failed"
```

The reason is in each runner's `error_message`.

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
