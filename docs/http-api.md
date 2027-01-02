# HTTP API

The server has an HTTP API for monitoring and management. [`arvmctl`](command-reference.md#arvmctl) uses it, and it is the better choice for scripts and monitoring systems. To manage arvm from a browser, turn on the [web dashboard](dashboard.md), which is served on the same address.

It listens on `127.0.0.1:8443` by default and uses plain HTTP, unless you enable [TLS](configuration.md#api).

```bash
curl http://localhost:8443/health
```

Example output:

```json
{"status":"ok","time":"2026-12-18T23:10:31Z"}
```

## Authentication

Whoever can use the API can delete runners, stop pools and [pause](command-reference.md#pause) arvm. Pools stay stopped and arvm stays paused after a restart, until someone changes that. `api.auth.mode` decides when a request needs a token:

| Mode | Requests without a token | Requests with a token |
|------|--------------------------|-----------------------|
| `none` | Can do everything except manage tokens, if their [origin](#requests-without-a-token) is allowed. | Work the same, since the token is ignored. |
| `optional` | Can do everything except manage tokens, if their [origin](#requests-without-a-token) is allowed. This is the default, except [on a Mac](#jobs-on-a-mac) with most backends. | Are limited to the token's scopes, and rejected if it is not valid. |
| `required` | Are rejected. | Are limited to the token's scopes, and rejected if it is not valid. |

**`optional` does not protect the API.** Anyone who can reach it can leave out the token, and still delete runners, stop pools and pause arvm. Set the mode to `required` if other users, machines or jobs can reach the API.

Managing tokens needs a token with the `admin` scope in every mode, including `none`. `/health`, `/ready` and the same paths under `/api/v1/` never need a token.

### Jobs on a Mac

**On a Mac, listening on `localhost` does not keep jobs out.** Programs that run containers and machines there, such as Orbstack, can pass on connections to servers that only listen on the Mac's `localhost`. So on a Mac, the default mode is `required`, unless all backends are of the type `orbstack` with [network isolation](orbstack.md#isolated-machines), which is on by default. Machines with it cannot connect to the API.

This concerns these backends:

- `orbstack` with `isolate_network: "false"` or `isolated: "false"`.
- `docker`, `incus-container`, `incus-vm` and `lxd`, also with a [`remote`](multiple-hosts.md). arvm cannot tell whether that is another machine, or a Linux machine on the same Mac. If it is another machine that cannot reach the Mac's `localhost`, you can set the mode to `optional`.

With containers and machines of Orbstack, this was tested. For other programs, such as Docker Desktop, arvm uses the same rule.

If you configured such a backend, `api.auth.mode` decides what arvm does:

| `api.auth.mode` | Behavior |
|-----------------|----------|
| Not set | The mode is `required`. When arvm starts, it logs why, and the command that [creates a token](#create-the-first-token). `arvmctl`, the dashboard, and programs that read the [metrics](#metrics) need one too. |
| `none` or `optional` | arvm keeps your setting. If jobs can reach the API, they can use it without a token. arvm logs a warning with the names of the backends when it starts. |
| `required` | Jobs need a token, like everyone else. |

[`arvm doctor`](command-reference.md#check-the-setup) reports the first two. In all other cases, and on Linux, the default is `optional`.

**If arvm itself runs in a Linux machine on a Mac,** it cannot tell. Orbstack passes the ports of such a machine on to the Mac's `localhost`, so jobs may be able to reach the API there too. Set the mode to `required`.

### Requests without a token

A browser on a machine that can reach arvm can also send it requests for a website. Browsers never add a token on their own, so arvm checks the requests that it accepts without one, and answers `403 Forbidden` if a check fails:

- **Host name:** over plain HTTP, the address of the server must be an IP address, `localhost`, a name that ends in `.localhost`, or a name in [`api.allowed_hosts`](configuration.md#api). The port does not matter.
- **Other websites:** requests that a browser sends for another website are refused, also from another port of the same host. Links still work, so other pages can link to `/api/v1/metrics` and the like. A website can also open such an address itself, again and again. It cannot read the answers, but arvm does the work. Only the mode `required` prevents that.

In `none` and `optional` mode, `arvmctl` and `curl` work without a token when they use `localhost` or an IP address. For a name such as `http://runner-host:8443`, add `runner-host` to `api.allowed_hosts`, or send a token in `optional` mode:

```yaml
api:
  allowed_hosts: [runner-host]
```

- In `none` mode, requests with a token are checked too, since it is ignored.
- Requests to `/health` and `/ready`, also under `/api/v1/`, and those that manage tokens are not checked.
- With [TLS](configuration.md#api), arvm does not check the host name. A browser that connects to arvm directly refuses a certificate for another name.
- **Over plain HTTP to another address than `localhost`,** browsers do not say that a request is for another website. arvm then still refuses requests that change something, and those of scripts that ask to read the answer. Others, such as those for images, are answered. On `localhost` or with [TLS](configuration.md#api), arvm recognizes these too. Only the mode `required` also prevents what a website can do with links.
- Behind a proxy, arvm can only check the host name that it receives. If the proxy connects over plain HTTP and passes on the original name, add that name to `api.allowed_hosts`, or send a token. If the proxy replaces the name or connects to arvm over TLS, the check cannot help: let the proxy accept only its own names, or set the mode to `required`.
- The checks do not protect the API from other users and programs that can reach it. Only `required` does.

### Scopes

| Scope | Allows |
|-------|--------|
| `read` | Every `GET` request. |
| `write` | Deleting runners, enabling and disabling pools, pausing and resuming arvm, and everything in `read`. |
| `admin` | Listing, creating and revoking tokens, and everything in `write`. |

### Create the first token

The API cannot create the first token, because that needs an admin token. Create it on the host of the server instead, as the user that runs arvm. For the [systemd service](systemd.md):

```bash
sudo -H -u arvm /usr/local/bin/arvm token create --config /etc/arvm/config.yaml --name admin --scope admin
```

If you run arvm as yourself, such as on a Mac:

```bash
arvm token create --config config.yaml --name admin --scope admin
```

Example output:

```text
Token ID: 5b0e3c1a-92d4-4f0b-8a57-6c1f2e9d7b34
Token: arvm_<64 hexadecimal digits>
Save this token - it will not be shown again.
```

- The server can be running or stopped, and does not need a restart.
- The command prints the path of the database that it used on stderr. It must be the one of the server, or the server does not know the token.
- Prefer running it as the server's user. If you run it as root and the directory that holds the database belongs to another user, the database files it creates are given to that user and the directory's group, so the server can still write to them. Files that already existed keep their owner. That directory must already exist, since arvm cannot tell who should own it otherwise: create it with the right owner, or run the command as the server's user. `arvm token list` does the same for the files it creates.
- A relative `data_dir` or `database.path` is relative to the current directory, so run the command from the directory where you start the server.
- Without `--config`, the command must run with the same `HOME`, `XDG_CONFIG_HOME` and `XDG_DATA_HOME` as the server, since they decide which [configuration and database](configuration.md#data-directory) it uses. Otherwise, pass `--config` and set an absolute `data_dir`.
- A configuration that root uses should set an absolute `data_dir`, and you should use `sudo -H` when you type the command yourself. Sudoers rules should pass `--config` and set `always_set_home`, and must not keep `XDG_CONFIG_HOME` or `XDG_DATA_HOME` or allow `SETENV`. Otherwise the user who calls `sudo` can [choose the configuration or database](configuration.md#data-directory).

arvm only stores a hash of each token, so a lost token cannot be shown again. Create a new one and revoke the old one by its ID. To find the ID, list the tokens on the host with `arvm token list`, which finds its configuration in the same way and also works while the server runs, or with an admin token through [`arvmctl token list`](command-reference.md#tokens) or `GET /api/v1/tokens`. Neither shows the tokens themselves. See [Token fields](#token-fields).

### Use a token

Send the token as a header:

```bash
curl -H "Authorization: Bearer $ARVM_TOKEN" http://localhost:8443/api/v1/runners
```

`arvmctl` reads the token from the `ARVM_TOKEN` environment variable, and the server address from `ARVM_SERVER`, when `--token` and `--server` are not given. Prefer the variable to `--token`, which leaves the token in your shell history and in the process list. See [arvmctl](command-reference.md#arvmctl).

Use an admin token to create others with only the scope they need, here or with [`arvmctl token create`](command-reference.md#tokens):

```bash
curl -X POST -H "Authorization: Bearer $ARVM_TOKEN" \
  -d '{"name":"monitoring","scopes":["read"]}' \
  http://localhost:8443/api/v1/tokens
```

Example output:

```json
{"id":"c2d7a1f0-3b6e-4d58-9e1c-7f4a8b2d6e90","name":"monitoring","scopes":["read"],"token":"arvm_<64 hexadecimal digits>"}
```

A token works until you revoke it, unless you say how long it is valid. For a token that expires, add `expires_in` with a duration such as `90m`, `12h`, `7d` or `1d12h`:

```bash
curl -X POST -H "Authorization: Bearer $ARVM_TOKEN" \
  -d '{"name":"release-test","scopes":["read"],"expires_in":"7d"}' \
  http://localhost:8443/api/v1/tokens
```

The answer then also has `expires_at`, the exact end in UTC. If `expires_in` is missing or empty, the token does not expire. Anything else that is not a duration above zero, also `null`, is refused with `400 Bad Request`, and no token is created.

- The clock of the server decides. After the end, the token no longer works from the next request on. Logs that are being followed keep streaming, as with a revoked token.
- The end of an `admin` token does not limit someone who has it, since it can create other tokens that stay valid. Revoke a token that must never work again, and check the [list of tokens](#token-fields) for others that it may have created.
- The end cannot be changed later. Create a new token instead.
- Every token can expire, also the last one with the `admin` scope. You can always create a new one on the host with [`arvm token create`](#create-the-first-token), without the API.

### Remote access

Over plain HTTP, anyone on the network path can read a token and use it. Keep `listen` on localhost and use an SSH tunnel:

```bash
ssh -L 8443:localhost:8443 my-host
```

On a Mac, `localhost` does not keep out all [jobs](#jobs-on-a-mac).

To listen on another address, set the mode to `required` and either enable [TLS](configuration.md#api) or use a reverse proxy that serves HTTPS. A proxy must pass the `Authorization` header on to arvm.

If arvm listens on an address other than localhost and the mode is `none` or `optional`, others on the network may be able to use the API without a token. arvm logs a warning when it starts, and [`arvm doctor`](command-reference.md#check-the-setup) shows one. If `listen` has a host name, they also warn if any of its addresses is not localhost, since arvm can use another address after the next start. TLS does not change this, since it does not ask for a token.

- arvm cannot see whether a firewall blocks the port. The warning only does not matter if the firewall keeps out others and also the jobs on this machine.
- arvm does not warn about a reverse proxy on the same machine. While arvm listens on localhost, it cannot tell that a proxy passes on requests from the network.

## Endpoints

| Method | Path | Description |
|--------|------|-------------|
| GET | `/health`, `/api/v1/health` | Check that the server responds. It does not check GitHub or the backends. |
| GET | `/ready`, `/api/v1/ready` | Check that arvm [can get jobs](#check-the-connection-to-github-and-gitea). |
| GET | `/api/v1/runners` | List runners. Filter with `pool` and `state`. |
| GET | `/api/v1/runners/{id}` | Get one runner, including why it failed. |
| GET | `/api/v1/runners/{id}/logs` | Get a [runner's logs](#runner-logs) as text. Follow them with `follow=true`. |
| DELETE | `/api/v1/runners/{id}` | Delete a runner and its instance, even if it is running a job. |
| GET | `/api/v1/pools` | List pools. |
| GET | `/api/v1/pools/{name}/status` | Count a pool's runners. |
| POST | `/api/v1/pools/{name}/enable` | Allow new runners in a pool. |
| POST | `/api/v1/pools/{name}/disable` | Stop creating runners in a pool, and remove those that have no job, also a [kept machine](configuration.md#keep-the-machine-of-a-failed-job). |
| GET | `/api/v1/pause` | Get whether arvm is [paused](command-reference.md#pause). |
| POST | `/api/v1/pause` | Pause arvm: create no runners, and remove those that have no job. |
| POST | `/api/v1/resume` | End a pause. |
| GET | `/api/v1/jobs` | List jobs. Filter with `pool`, and with `since` as a duration such as `24h`, the default, `7d` or `1d12h`. |
| GET | `/api/v1/usage` | Show how many minutes the jobs of each repository used. Filter with `pool`, and with `since` as a duration such as `30d`, the default, or `24h`. An invalid `since` gives `400 Bad Request`. |
| GET | `/api/v1/metrics` | Get the [metrics](#metrics) in the Prometheus format. |
| POST | `/api/v1/tokens` | Create a token from a `name`, a list of `scopes` and, if it should [expire](#use-a-token), `expires_in`. Returns `201 Created` with the token, which is not shown again. |
| GET | `/api/v1/tokens` | List [tokens](#token-fields), without the tokens themselves. |
| DELETE | `/api/v1/tokens/{id}` | Revoke a token. |

- Deleting a runner, changing a pool, pausing, resuming and revoking a token return `204 No Content`.
- If deleting a runner takes longer than 20 seconds, the answer is `202 Accepted`. The deletion goes on, also if the client disconnects before that, and the runner is `terminating` until it is done. The answer is also `202` if the instance is gone, but the runner's provider could not be reached to remove the runner there.
- If deleting a runner fails, repeat the request. arvm also tries again by itself, but [not while the runner has a job](architecture.md#runners-that-may-have-a-job).
- Errors are JSON, such as `{"error":"Runner not found"}`. Unknown paths, unsupported methods and errors while collecting metrics return plain text.
- `401 Unauthorized` means that the token is missing, unknown, revoked or expired. `403 Forbidden` means that it is valid, but does not have the [scope](#scopes) that the request needs, or that a [request without a token](#requests-without-a-token) is not allowed. The error says which.
- Enabling or disabling a pool that does not exist returns `404`.
- Pausing and disabling a pool do not wait until runners are removed. Repeating a request changes nothing.
- `/api/v1/pause` returns `{"paused": true, "since": "2026-01-02T03:04:05Z", "waiting_jobs": 2}`. Without a pause, `since` is missing. `waiting_jobs` is the number of jobs for arvm that wait for a runner, like `arvm_queue_size`.
- An invalid or negative `since` is ignored, and the default is used.

## Runner fields

`/api/v1/runners` returns a list of runners, and `/api/v1/runners/{id}` a single one. Example runner:

```json
{
  "id": "1f0c6f5e-7a53-4c0e-9b2e-3d1f4a5b6c7d",
  "name": "arvm-linux-runners-1f0c6f5e",
  "pool_id": "linux-runners",
  "backend_type": "orbstack",
  "provider": "github",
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
| `name` | Name of the runner, also at its provider. |
| `pool_id` | Name of its pool. |
| `backend_type` | Name of the backend that its instance runs on. |
| `provider` | Where the runner is registered: `github` or `gitea`. |
| `instance_id` | Name of its instance in the backend. Left out until arvm starts to create it. |
| `github_runner_id` | ID that the provider gave the runner. Left out until it is registered. |
| `state` | One of the [runner states](architecture.md#runner-states). |
| `current_job_id` | The `github_job_id` of its job. Left out until it gets one. |
| `error_message` | Why the runner failed. Left out if it did not. |
| `created_at`, `updated_at` | When the runner was created and last changed. |

`github_runner_id` holds the ID of the runner's provider, whichever it is. It keeps its name so that existing scripts work.

## Pool fields

`/api/v1/pools` returns a list of pools, and `/api/v1/pools/{name}/status` the status of one. Example pool and status:

```json
{
  "name": "linux-runners",
  "backend": "pi1",
  "labels": ["self-hosted", "linux"],
  "max_runners": 4,
  "enabled": true,
  "available": true
}
```

```json
{
  "name": "linux-runners",
  "enabled": true,
  "available": true,
  "total_runners": 3,
  "idle_runners": 1,
  "busy_runners": 2,
  "pending_runners": 0
}
```

| Field | Description |
|-------|-------------|
| `enabled` | Whether new runners are allowed in the pool. |
| `available` | `false` if the pool's backend did not work when arvm started, and [has not worked since](multiple-hosts.md#hosts-that-are-down). The pool gets no runners then. Servers of older versions do not send it. It stays `true` while the backend has too little [free disk space](orbstack.md#free-disk-space), although the pool gets no runners then either. |
| `pending_runners` | Runners that are being set up. |

## Job fields

`/api/v1/jobs` returns a list of jobs, newest first. It is `[]` if there are none. Example job:

```json
{
  "id": 7,
  "provider": "github",
  "github_job_id": 1001,
  "github_run_id": 2002,
  "run_url": "https://github.com/my-org/my-repo/actions/runs/2002",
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
  "completed_at": "2026-12-18T23:14:02Z",
  "resources": {
    "cpu_seconds": 312.4,
    "memory_peak_mb": 2950,
    "disk_used_mb": 4100
  }
}
```

| Field | Description |
|-------|-------------|
| `id` | ID of the job in arvm. |
| `provider` | Where the job comes from: `github` or `gitea`. |
| `github_job_id` | ID that the provider gave the job. On GitHub, it is given when the job is assigned to arvm. |
| `github_run_id` | ID that the provider gave the workflow run. |
| `run_url` | Address of the workflow run on GitHub. Left out if the run or the repository is not known, for jobs of other providers, and for jobs from before the [GitHub server was changed](configuration.md#changing-the-server). |
| `runner_id` | The `id` of the runner that ran the job. |
| `pool_id` | Name of the runner's pool. |
| `repository` | Repository of the workflow, as `owner/name`. |
| `workflow` | Path and Git ref of the workflow file. Left out for Gitea jobs. |
| `job_name` | Name of the job. |
| `labels` | Labels that the job asked for. |
| `status` | `in_progress`, `completed`, or `unknown` if the runner is gone but arvm [got no message that the job is over](architecture.md#jobs-without-an-end). |
| `result` | Result that the provider reported, such as `succeeded`. Left out until the job completes. |
| `queued_at`, `assigned_at`, `started_at`, `completed_at` | When the job was queued, assigned to arvm, started and completed. Gitea jobs have no `assigned_at`. `started_at` is the time that the provider reports. If it reports none, it is the time when arvm got the message, and it is left out if arvm missed that message. Older versions always used the time of the message. |
| `resources` | What the job used, see [below](#resources-of-a-job). |

Every job has `id`, `provider`, `github_job_id`, `pool_id`, `status` and `queued_at`. The other fields are left out when they have no value, such as `completed_at` while the job runs. Jobs with the status `unknown` have no `result` and no `completed_at` either.

`github_job_id` and `github_run_id` hold the IDs of the job's provider, whichever it is. Two providers can give different jobs the same ID, so use them together with `provider`.

### Resources of a job

`resources` has what a job used, to [choose the limits](backends.md#choose-limits) of its pool. arvm saves it when the job is over, and leaves out each number that it does not know, or all of `resources`, as for jobs of older versions.

| Field | Description |
|-------|-------------|
| `cpu_seconds` | CPU time in seconds, rounded up to one decimal place. |
| `memory_peak_mb` | The most memory in use at one time. |
| `disk_used_mb` | The most disk space in use at one time, apart from what was in use when the runner started. Only for VMs. |
| `disk_end_mb` | The same at the end of the job, instead of `disk_used_mb`. Only for Orbstack. |

Memory and disk are in MB of 1024 KB, as in `memory_mb`, and rounded up. A job can change its own numbers, so do not rely on them for anything but choosing limits.

## Usage fields

`/api/v1/usage` adds up the completed jobs that ended in a period, which ends now. A job that started before the period counts in full, and one that still runs does not count. Example:

```json
{
  "since": "2026-11-25T09:00:00Z",
  "covered_since": "2026-12-01T09:00:00Z",
  "usage": [
    {
      "repository": "my-org/my-repo",
      "pool": "linux-runners",
      "jobs": 4,
      "unknown": 1,
      "minutes": 3.5,
      "billed_minutes": 4,
      "cost": 0.024
    }
  ]
}
```

| Field | Description |
|-------|-------------|
| `since` | Start of the period that you asked for. |
| `covered_since` | Time since when the numbers cover all jobs. It is later than `since` if arvm did not run yet, or if it [deleted older jobs](configuration.md#storage), also after you raised the retention. After an update from a version without this report, it is the end of the oldest job. After a restore, the jobs since the backup are missing, and this time does not show that. |
| `usage` | One entry for each repository and pool, those with the most minutes first. It is `[]` if there are no jobs. |
| `repository`, `pool` | Repository, as `owner/name`, and name of the pool. `repository` is empty if arvm does not know it. |
| `jobs` | Number of jobs. |
| `unknown` | How many of them have no duration, such as jobs with the status `unknown` or with impossible times. They have no minutes. |
| `minutes` | How long the jobs ran, with two decimals. |
| `billed_minutes` | The same with each job rounded up to a whole minute, as GitHub does. |
| `cost` | `billed_minutes` times the present [`price_per_minute`](configuration.md#estimated-costs) of the pool, with four decimals. Left out if the pool has none. |

arvm makes one report at a time, since each one reads all stored jobs. If others take longer than 10 seconds, the answer is `503 Service Unavailable`.

## Token fields

`/api/v1/tokens` returns a list of every token, oldest first, including revoked and expired ones. `arvm token list` prints the same list. Neither shows the token or its hash. Example token:

```json
{
  "id": "c2d7a1f0-3b6e-4d58-9e1c-7f4a8b2d6e90",
  "name": "monitoring",
  "scopes": ["read"],
  "created_at": "2026-12-18T23:08:10Z",
  "last_used_at": "2026-12-19T08:00:00Z",
  "revoked": false
}
```

| Field | Description |
|-------|-------------|
| `id` | ID of the token, for revoking it. |
| `name` | Name given when the token was created. |
| `scopes` | What the token [allows](#scopes). |
| `created_at` | When the token was created. |
| `last_used_at` | When the token was last used, saved at most once a minute. |
| `expires_at` | When the token stops working. Left out if it does not expire. |
| `revoked` | Whether the token was revoked. |

Every token has `id`, `scopes`, `created_at` and `revoked`. The other fields are left out when they have no value, such as `last_used_at` for a token that was never used.

## Runner logs

Use a runner's logs to see why its setup failed or whether it connected to GitHub:

```bash
curl http://localhost:8443/api/v1/runners/1f0c6f5e-7a53-4c0e-9b2e-3d1f4a5b6c7d/logs
```

Example output:

```text
[2026-12-18T23:10:28Z] [setup] Setting up libicu74:amd64 (74.2-1ubuntu3.1) ...
[runner] Current runner version: '2.339.1'
[runner] 2026-12-18 23:10:31Z: Listening for Jobs
[runner] 2026-12-18 23:10:32Z: Running job: build
```

Each line starts with where it comes from:

| Source | Content |
|--------|---------|
| `setup` | Output of the scripts that install the Actions runner, or gitea-runner, and, with `nested`, Docker, and of the pool's [setup script](backends.md#preparing-images-and-tools). Also says whether the [runner of the image](backends.md#images-that-contain-the-runner) was used or replaced, if there is one. |
| `error` | Why the runner could not be provisioned or did not connect, or why its output could not be read. |
| `console` | Console log of the instance. Only stored when provisioning fails, and empty on Orbstack. |
| `runner` | Output of the Actions runner or gitea-runner. It has its own times. |
| `instance` | How many processes in the instance were [killed for lack of memory](backends.md#processes-killed-for-lack-of-memory), or how a Docker container stopped before arvm deleted it. |
| `limit` | Says that arvm stopped the job, since it ran longer than the pool's [`max_job_time`](configuration.md#job-time-limit). |
| `shell` | Says that someone started a shell or a command in the instance with [`arvm shell`](command-reference.md#open-a-shell-in-a-runner). |
| `diag` | The end of the Actions runner's own logs, `Runner_*.log` and `Worker_*.log` in its `_diag` directory. Only for [lost runners](#lost-runners) on GitHub. |

- **Job output:** the output of a job's steps is not in these logs. Read it on GitHub.
- **After deletion:** the logs stay available until their [retention](configuration.md#storage) ends. The request then returns `404 Not Found`, as for a runner that never existed.
- **Size:** arvm keeps the last 256 KiB of the output of each script, of the console log and of the Actions runner. A line says so if earlier output was cut. Of each file in `_diag`, it keeps the last 64 KiB.
- **Who can read them:** everyone who can read runners. In `optional` mode, that is everyone who can reach the API, also [without a token](#authentication), and that can include [jobs on a Mac](#jobs-on-a-mac). With [`api.auth.mode: required`](configuration.md#api), they need a token with the [scope](#scopes) `read`.
- **What `diag` can have:** `Worker_*.log` has the message about the job, also for private repositories: the scripts of its steps, inputs and variables, and the event that started it, for example with commit messages and the text of a pull request. The runner hides the secrets that GitHub knows. arvm also hides what looks like a secret: GitHub's and its own tokens, private keys, the values of names such as `token` or `password`, user names and passwords in `http` and `https` addresses, passwords in other ones, and everything after the `?` of an `http` or `https` address, up to a space or the end of the text in quotes. It cannot find every secret: for example, it does not know other names, and does not recognize a secret that is split or encoded. It can also hide something harmless.
- **No proof:** a job can change these files and the numbers in its instance, so take them as a hint.
- **Hidden content:** the just-in-time configuration that registers a GitHub runner, and the registration and token of a Gitea runner, are replaced by `*`, and control characters by `?`.
- **Missing output:** arvm reads the Actions runner's output from the instance, and saves it just before it deletes the instance. If the instance does not answer within 10 seconds, it is deleted without saving. From a [kept machine](configuration.md#keep-the-machine-of-a-failed-job), arvm reads it once when the job has ended, and never later, since someone can change it then.

With `follow=true`, the response first has the existing logs and then new lines every few seconds. It ends when the runner is deleted, when its machine is [kept](configuration.md#keep-the-machine-of-a-failed-job) after a failed job, or when arvm stops. The [dashboard](dashboard.md) follows logs the same way, at `/runners/{id}/logs?follow=1`:

```bash
curl -N "http://localhost:8443/api/v1/runners/1f0c6f5e-7a53-4c0e-9b2e-3d1f4a5b6c7d/logs?follow=true"
```

## Find out why a runner failed

A failed runner stays listed for about five minutes, but its instance is deleted at once. List the failed runners:

```bash
curl "http://localhost:8443/api/v1/runners?state=failed"
```

The reason is in each runner's `error_message`, which only has a part of a long output. Its [logs](#runner-logs) have the output of the setup and the console log, which are saved before the instance is deleted. They stay available after the runner is gone. If a tool such as `docker` or `incus` failed to create the instance, both only have [the end of its output](backends.md).

While a runner still has its instance, you can look into it with [`arvm shell`](command-reference.md#open-a-shell-in-a-runner) on the host of the server. The API cannot do that.

The error `the runner did not connect to GitHub within 2m0s` means that the runner was started, but that GitHub [says it is offline](architecture.md#runners-that-do-not-connect). The lines that start with `[runner]` in its logs usually have the reason, such as a missing library or a network that does not reach GitHub.

### Look into the machine of a failed job

A job can fail although its runner works. If its log does not say why, a pool can [keep its machine](configuration.md#keep-the-machine-of-a-failed-job) for a while. The runner then has the state `kept`, and `kept_until` is when arvm deletes it:

```bash
curl "http://localhost:8443/api/v1/runners?state=kept"
```

Until then, [`arvm shell`](command-reference.md#open-a-shell-in-a-runner) on the host of the server opens a shell in it.

### Lost runners

A runner is lost if it disappears before arvm has seen its job end:

- GitHub no longer knows the runner.
- GitHub ends the job with the result `abandoned`, since the runner stopped reporting.
- The runner is idle, but [not connected to GitHub](architecture.md#runners-that-do-not-connect).

Look at the lines that start with `[instance]` and `[diag]` in its logs. For example, a Docker container that ran out of memory:

```text
[2026-12-18T23:10:28Z] [instance] The container stopped with exit code 137.
[2026-12-18T23:10:28Z] [instance] Docker reports that it ran out of memory.
```

Nothing inside a stopped container can be read, so there are no `[diag]` lines then.

A runner whose job arvm stopped because of [`max_job_time`](configuration.md#job-time-limit) is not lost.

If the job succeeded after all, for example while arvm was stopped, arvm deletes the `[diag]` lines when GitHub reports that.

## Metrics

Use the metrics to see whether jobs are waiting, how long they run and what fails. The endpoint returns them in the format of [Prometheus](https://prometheus.io/):

```bash
curl http://localhost:8443/api/v1/metrics
```

Part of an example output:

```text
# HELP arvm_queue_size Jobs for arvm that wait for a runner.
# TYPE arvm_queue_size gauge
arvm_queue_size 3
# HELP arvm_runners Runners that exist, by state.
# TYPE arvm_runners gauge
arvm_runners{pool="linux-runners",state="busy"} 2
arvm_runners{pool="linux-runners",state="failed"} 0
```

### Check the connection to GitHub and Gitea

`/ready` answers `200` with `{"status":"ready"}` if arvm can get jobs from each provider that has pools. The [dashboard](dashboard.md) shows the same:

- **GitHub:** it answered for every scale set in the last 3 minutes.
- **Gitea:** it answered in the last 3 minutes plus `gitea.poll_interval`, which is 10 seconds by default.

Otherwise it answers `503` with `{"status":"not ready"}`. The log says why. arvm can also [send you a message](notifications.md).

```bash
curl --max-time 5 http://localhost:8443/ready
```

- GitHub answers each request for jobs after about a minute, also if there are none. Only these answers count, and the first session after a start or after such an answer. Further sessions do not, so that arvm is also not ready if it can connect again and again but gets no jobs. arvm is therefore also not ready while GitHub refuses its requests for longer than 3 minutes, for example because of a rate limit or a revoked key. A question to `/ready` sends no request to GitHub.
- arvm follows redirects of GitHub only on the same server. Otherwise the error in the log contains `refused a redirect to another server` and the address of that server. If `github.api_url` is outdated, correct it. If not, [open an issue](https://github.com/josegonzalez/actions-runner-vm/issues) with the message.
- arvm also refuses a redirect to an address with a user or password. Errors show the addresses of its requests to GitHub without their query, since it can have a signature. If GitHub reports success with an answer that arvm cannot read, the error only has the status and that the answer is invalid. The text of an answer with an error status is shown, but long texts are cut.
- arvm asks Gitea for its jobs after each `gitea.poll_interval`. If that fails, it tries again after 10 seconds, or after the interval if that is shorter, but not before 5 seconds. After several failures in a row it waits longer, up to 5 minutes. Only complete answers count, so arvm is also not ready if the token was revoked. A question to `/ready` sends no request to Gitea either.
- After a lost connection, and after the machine slept, it can take these 3 minutes until arvm is not ready.
- After a start, arvm is not ready until GitHub has answered for every scale set, and Gitea once. While arvm checks the backends, it does not answer at all, so give each check a time limit of a few seconds.
- Paused pools and full pools change nothing, and backends are not checked.
- Do not restart arvm because it is not ready, which does not help against a lost connection. Use `/health` for that.

### Scrape with Prometheus

Create a token with only the `read` scope, as in [Use a token](#use-a-token), and save it in a file that only Prometheus's user can read (`chmod 600`). In `none` and `optional` mode, you can leave out `authorization` if the target is `localhost`, an IP address or a name in [`api.allowed_hosts`](configuration.md#api).

```yaml
scrape_configs:
  - job_name: arvm
    metrics_path: /api/v1/metrics
    authorization:
      credentials_file: /etc/prometheus/arvm-token
    static_configs:
      - targets: ["localhost:8443"]
```

Add `scheme: https` if you enabled [TLS](configuration.md#api).

### Read with an OpenTelemetry collector

The [Prometheus receiver](https://github.com/open-telemetry/opentelemetry-collector-contrib/tree/main/receiver/prometheusreceiver) of the OpenTelemetry collector reads the metrics as Prometheus does, without a Prometheus server. The core and the contrib distribution both have it. Create a token with only the `read` scope, as for Prometheus, and save it in a file that only the collector's user can read (`chmod 600`). The file must belong to that user, which is 10001 in the official container image:

```yaml
receivers:
  prometheus:
    config:
      scrape_configs:
        - job_name: arvm
          metrics_path: /api/v1/metrics
          authorization:
            credentials_file: /etc/otelcol/arvm-token
          static_configs:
            - targets: ["localhost:8443"]

exporters:
  otlp_http:
    endpoint: https://otlp.example.com

service:
  pipelines:
    metrics:
      receivers: [prometheus]
      exporters: [otlp_http]
```

- You can leave out `authorization` in the same cases as for Prometheus. Add `scheme: https` if you enabled TLS.
- The names of the metrics are those in the tables below. The receiver adds `up`, which is `0` if it cannot read them, and a few about reading, such as `scrape_duration_seconds`. A histogram is one metric there, and not three with `_bucket`, `_sum` and `_count`. The metrics contain the names of pools and backends, and that of the organization or repository in `github.scope.name`.
- arvm only listens on `localhost` by default. Keep it that way, and run the collector's container with `--network host`. This also works on a Mac with Orbstack, and with Docker Desktop 4.34 or later if you enable host networking in its settings. With `host.docker.internal` as the target instead, use a token in `optional` or `required` mode, or add the name to [`api.allowed_hosts`](configuration.md#api). If arvm has to listen on another address, set `api.auth.mode` to `required` and use TLS, see [Remote access](#remote-access): in `optional` mode, anyone who reaches the API can leave out the token and delete runners. On a Mac, also see [what jobs can reach](#jobs-on-a-mac).
- Before version 0.144.0, `otlp_http` was called `otlphttp`. The example was tested with version 0.167.0.
- The collector has to reach arvm's API. Running a collector next to arvm that passes the data on is better than opening the API to the network.
- The receiver has the stability "beta", and its README lists limitations when several copies of a collector run: each one reads arvm's metrics.

### Alert when jobs wait

A queue size that stays above zero means that the pools are full or that runners fail to start. This alerting rule fires after 15 minutes:

```yaml
groups:
  - name: arvm
    rules:
      - alert: ArvmJobsWaiting
        expr: arvm_queue_size > 0
        for: 15m
        annotations:
          summary: Jobs have been waiting for a runner for 15 minutes
```

To tell the two causes apart, check whether `rate(arvm_runner_provisioning_failures_total[15m])` is above zero.

### Alert when jobs wait long

The queue can be short although each job waits long, for example since a pool is a little too small or its runners start slowly. This rule fires if more than one in ten jobs of a pool that started in the last hour waited longer than 5 minutes:

```yaml
groups:
  - name: arvm-wait
    rules:
      - alert: ArvmJobsWaitLong
        expr: |
          histogram_quantile(0.9, sum by (instance, pool, le) (rate(arvm_job_wait_seconds_bucket[1h]))) > 300
          unless on (instance) max_over_time(arvm_paused[2h]) == 1
        annotations:
          summary: Jobs of the pool {{ $labels.pool }} wait long for a runner
```

The last line of `expr` leaves out a [pause](command-reference.md#pause) and the time after it, in which the jobs start that waited for its end. Without that line, the rule fires after a long pause. On a server with few jobs, a single one that waited long is enough for the rule to fire.

### Alert when GitHub does not answer

Without a connection to GitHub, jobs stay queued there and the queue size does not change. This rule fires about 8 minutes after the last answer, so that it does not fire during a start:

```yaml
groups:
  - name: arvm-connection
    rules:
      - alert: ArvmNoConnection
        expr: time() - arvm_github_last_response_timestamp_seconds > 180
        for: 5m
        annotations:
          summary: arvm cannot get jobs from GitHub
```

### Alert when GitHub's rate limit runs out

This rule fires if less than a tenth of the requests is left that [GitHub allows per hour](#githubs-rate-limits):

```yaml
groups:
  - name: arvm-rate-limit
    rules:
      - alert: ArvmGitHubRateLimit
        expr: arvm_github_rate_limit_remaining / arvm_github_rate_limit < 0.1
        annotations:
          summary: Few requests to GitHub are left for {{ $labels.scope }} ({{ $labels.resource }})
```

### Alert when Gitea does not answer

There is no metric for the time of Gitea's last answer. Alert on `/ready`, or on [`arvm_gitea_requests_total`](#events). This rule fires if arvm has asked Gitea for jobs for 15 minutes without an answer with status `200`:

```yaml
groups:
  - name: arvm-gitea-connection
    rules:
      - alert: ArvmNoGiteaConnection
        expr: |
          sum by (instance) (increase(arvm_gitea_requests_total{endpoint="jobs"}[15m])) > 0
          unless sum by (instance) (increase(arvm_gitea_requests_total{endpoint="jobs",code="200"}[15m])) > 0
        for: 5m
        annotations:
          summary: arvm cannot get jobs from Gitea
```

### State

These are read when Prometheus asks for them:

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `arvm_queue_size` | Gauge | None | Jobs for arvm that wait for a runner. For GitHub, these are the jobs that it assigned to a scale set, and for Gitea the queued jobs whose labels a pool has. |
| `arvm_active_jobs` | Gauge | None | Jobs that are running. |
| `arvm_runners` | Gauge | `pool`, `state` | Runners that exist. Each pool has all [states](architecture.md#runner-states), also those with 0 runners. |
| `arvm_github_last_response_timestamp_seconds` | Gauge | None | Unix time of GitHub's last answer for the [scale set](architecture.md#scale-sets) for which that is the longest ago. `0` until GitHub has answered for all of them. Missing if there are no GitHub pools. |
| `arvm_pool_max_runners` | Gauge | `pool` | The pool's `max_runners`. |
| `arvm_paused` | Gauge | None | `1` while arvm is [paused](command-reference.md#pause), otherwise `0`. |
| `arvm_pool_enabled` | Gauge | `pool` | `0` if the pool is disabled, otherwise `1`. A pause does not change it. `count(arvm_pool_enabled)` is the number of pools. |

- `arvm_github_last_response_timestamp_seconds` has the same time for GitHub as [`/ready`](#check-the-connection-to-github-and-gitea).
- The numbers of waiting and running jobs come from GitHub and Gitea. They keep their last value while arvm has no connection to them.
- If arvm cannot read its database, the request returns `500` without any metrics, instead of wrong numbers. Prometheus then sets `up` to `0`.

### GitHub's rate limits

GitHub limits how many requests to its REST API the installation of the app may send per hour. Other programs that use the same installation share these limits. arvm reads them when it starts and then once a minute, which does not count against them. Prometheus gets the last answer:

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `arvm_github_rate_limit` | Gauge | `scope`, `resource` | Requests that GitHub allows per hour. |
| `arvm_github_rate_limit_remaining` | Gauge | `scope`, `resource` | Requests that are left until GitHub resets the limit. |

- `scope` is `github.scope.name` from the configuration.
- `resource` is `core` for most requests, or `actions_runner_registration` for those that register runners. One that is not in GitHub's answer has no metrics.
- If GitHub does not answer or refuses the request, the metrics are missing until it answers. arvm logs a warning, at most one per hour, and waits longer after each failure, up to an hour. While GitHub asks arvm to wait, it does not send this request, and the metrics are missing too. The log says so if that takes longer than a minute, at most once per hour. They are also missing without a [`github`](configuration.md#github) section, and with a GitHub Enterprise Server that has no rate limits.
- The requests for jobs go to another service of GitHub, which these numbers are not about.

### Events

Counters and histograms start at 0 when arvm starts:

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `arvm_jobs_completed_total` | Counter | `pool`, `result` | Jobs that completed on a runner. |
| `arvm_job_wait_seconds` | Histogram | `pool` | How long a job waited until a runner got it, whatever the reason. GitHub and Gitea are measured [differently](#how-the-wait-of-a-job-is-measured). |
| `arvm_job_duration_seconds` | Histogram | `pool` | Time from when a runner got a job until the job completed. |
| `arvm_runner_provisioning_duration_seconds` | Histogram | `pool`, `backend` | Time to create an instance and start a runner in it, without waiting for other runners to be provisioned. Includes waiting for a [base](orbstack.md#cloning-runners-from-a-base) to be built. Only includes runners that connected to GitHub or got a job, but not the time until then. Runners that are kept without a clear answer from GitHub are included too. |
| `arvm_runner_provisioning_failures_total` | Counter | `pool`, `backend` | Runners that could not be provisioned, or that did not connect to GitHub. |
| `arvm_base_builds_total` | Counter | `backend`, `result` | Builds of [bases](orbstack.md#cloning-runners-from-a-base) that runners are cloned from, including those in the background. `backend` is that of the runner that started the build. Only exists for backends with cloning. |
| `arvm_api_requests_total` | Counter | `method`, `path`, `code` | Requests to this API and the [dashboard](dashboard.md) that ended. |
| `arvm_api_request_duration_seconds` | Histogram | `method`, `path` | Time to answer requests to this API and the dashboard. Requests that follow logs are left out, since they take as long as the client wants. |
| `arvm_github_requests_total` | Counter | `endpoint`, `method`, `code` | HTTP requests sent to GitHub, including retries. |
| `arvm_gitea_requests_total` | Counter | `endpoint`, `method`, `code` | HTTP requests sent to Gitea. |
| `arvm_backend_operations_total` | Counter | `backend`, `operation`, `result` | Operations on [backends](backends.md), such as `create`, `exec` and `delete`. |

| Label | Values |
|-------|--------|
| `pool`, `backend` | Names from the configuration. |
| `result` of a job | `succeeded`, `failed`, `canceled`, `skipped` or `abandoned`, as GitHub or Gitea reports it, and `other` for anything else. |
| `result` of a build | `success`, `error`, or `canceled` if arvm stopped. A build that takes too long is an `error`. |
| `result` of an operation | `success`, `error`, or `canceled` if arvm stopped or a client stopped following logs. A command in an instance that exits with an error is still a `success`. |
| `path` | Path from [Endpoints](#endpoints), with placeholders such as `{id}`, or of a dashboard page, such as `/runners/{id}`, and `/static/` for its styles and scripts. `unmatched` for requests to anything else, or with a method that the path does not support. |
| `method` | HTTP method, or `other` if it is not a common one. |
| `code` | HTTP status. For GitHub and Gitea, `error` if there was no response, or `canceled` if arvm stopped waiting for one. |
| `endpoint` | For GitHub: `access_token`, `registration_token`, `runner_registration`, `scale_sets`, `sessions`, `messages`, `acquire_jobs`, `jit_config`, `runners`, `rate_limit` or `other`. For Gitea: `jobs`, `runners`, `registration_token`, `register` or `other`. |

- `arvm_runner_provisioning_duration_seconds` is the time until a runner is started. It does not include waiting for one of the places of [`dispatch_concurrency`](configuration.md#global), or the runner's connection to GitHub.
- arvm waits for jobs by asking GitHub for `messages`. GitHub answers when there is one, or after about a minute, so a steady number of these requests is normal.
- Following the logs of a runner reads them with an `exec` every two seconds.
- arvm asks Gitea for its queued and its running jobs after each `gitea.poll_interval`, so a steady number of requests for `jobs` is normal too.
- A job is counted once, also if GitHub reports it again after a restart. Jobs that are canceled before a runner gets them are not counted.

The output also has the standard metrics of the Go runtime and the process, which start with `go_` and `process_`.

#### How the wait of a job is measured

`arvm_job_wait_seconds` includes the time while arvm was [paused](command-reference.md#pause) or the pool was disabled. Jobs that were canceled before a runner got them are not included, and neither are jobs that still wait. `arvm_queue_size` shows the latter. A job that starts again since its runner was lost counts once, for its first runner.

- **GitHub:** from when GitHub queued the job until the runner got it, by the times of GitHub, not the clock of the host. This includes the time while arvm was not running. Only if GitHub does not say when the runner got the job, the time when arvm heard of it counts.
- **Gitea:** from the first request in which arvm sees the job waiting to the first one in which it runs. Gitea's own times would include the jobs that a job `needs`, since Gitea creates all jobs when a workflow starts.
  - The value is only exact to about one [`gitea.poll_interval`](configuration.md#gitea). A job that starts between two requests counts as 0, so the lowest bucket has all very short waits. One that also ends before the next request is not counted. If a list of jobs is incomplete, for example since there are too many, such short waits are left out.
  - Jobs that already waited when arvm started are not included.
  - The time while Gitea does not answer is included if arvm saw the job before. Otherwise the wait starts with the next answer, or the job is left out if it already runs by then.

## See also

- [Command reference](command-reference.md) - the same operations from the command line
- [Configuration](configuration.md#api) - address, authentication mode and TLS
- [Web dashboard](dashboard.md) - the same operations in a browser
- [Architecture](architecture.md#runner-states) - what the states mean
