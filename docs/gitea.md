# Gitea

arvm can also run the jobs of [Gitea Actions](https://docs.gitea.com/usage/actions/overview) on a self-hosted Gitea server. It works with Gitea alone, or with GitHub and Gitea at the same time. Each [pool](configuration.md#pools) serves one of them, since a waiting runner is registered with one server.

arvm asks Gitea for its queued and running jobs, so Gitea never has to reach arvm. For each new runner, arvm registers an ephemeral runner itself and passes only that runner's credentials to the instance. The shared registration token never gets there. The steps of a job run directly on the instance, not in a container of their own.

## Requirements

- **Gitea 28.5.0 or later,** with Actions turned on. Older versions are not supported.
- **Network:** arvm and every instance must reach Gitea at `gitea.url`, so `localhost` does not work. Plain HTTP and private addresses are allowed, but over HTTP anyone on the network path can read the tokens.
- **Orbstack:** runners cannot connect to servers on your Mac or on other Orbstack machines by default. If Gitea runs there, set [`isolate_network: "false"`](backends.md#isolated-machines) on the backend.
- **Certificates:** if a private certificate authority signed Gitea's certificate, the host of arvm and the [images](#images) must both trust it. There is no setting to skip the check.

## Create an access token

arvm signs in to Gitea with an access token. The user and the scopes of the token that it needs depend on `gitea.scope.type`:

| `scope.type` | Runners take jobs of | User of the token | Scopes of the token |
|--------------|----------------------|-------------------|---------------------|
| `instance` | All repositories | An administrator of the server | `write:admin` and `read:repository` |
| `organization` | The repositories of one organization | An owner of the organization | `write:organization` and `read:repository` |
| `repository` | One repository | An administrator of the repository | `write:repository` |

Create the token in the user's settings in Gitea, or on the Gitea server with its command line, here for a user named `arvm` and the `organization` type:

```bash
gitea admin user generate-access-token --username arvm --scopes write:organization,read:repository --raw
```

Save the token in a file that only the user of arvm can read. arvm reads it at startup, so restart arvm after you replace it.

## Configure arvm

Add a [`gitea` section](configuration.md#gitea), and set `provider: gitea` on the pools that run its jobs. This configuration serves one organization with Orbstack:

```yaml
gitea:
  url: https://gitea.example.com
  token_path: /etc/arvm/gitea-token
  scope:
    type: organization
    name: my-org

backends:
  - name: orbstack-local
    type: orbstack

pools:
  - name: gitea-linux
    provider: gitea
    backend: orbstack-local
    labels: [self-hosted, linux, x64]
    instance:
      image: ubuntu:24.04
      user_data: /etc/arvm/user-data.yaml
    max_runners: 4
    ephemeral: true
```

The `user_data` file installs what the [image](#images) lacks:

```yaml
#cloud-config
package_update: true
packages:
  - curl
  - git
```

Then a job with these labels runs on arvm. For example, save this as `.gitea/workflows/arvm.yml` in a repository of the organization:

```yaml
name: arvm
on: push

jobs:
  hello:
    runs-on: [self-hosted, linux, x64]
    steps:
      - run: echo "Running on $(hostname)"
```

### GitHub and Gitea together

With both a `github` and a `gitea` section, one arvm server serves both:

```yaml
github:
  app_id: 123456
  installation_id: 78901234
  private_key_path: /etc/arvm/github-app.pem
  scope:
    type: organization
    name: my-org

gitea:
  url: https://gitea.example.com
  token_path: /etc/arvm/gitea-token
  scope:
    type: organization
    name: my-org

backends:
  - name: orbstack-local
    type: orbstack

pools:
  - name: github-linux
    provider: github
    backend: orbstack-local
    labels: [self-hosted, linux, x64]
    instance:
      image: ubuntu:24.04
    max_runners: 4
    ephemeral: true
  - name: gitea-linux
    provider: gitea
    backend: orbstack-local
    labels: [self-hosted, linux, x64]
    instance:
      image: ubuntu:24.04
      user_data: /etc/arvm/user-data.yaml
    max_runners: 4
    ephemeral: true
```

Set `provider` on each pool. A pool without it belongs to GitHub if there is a `github` section, and to Gitea only if there is none. Removing the `github` section would therefore silently move such a pool.

Pools of GitHub and Gitea never share jobs, also if they have the same labels.

### The shared limit

[`global.max_concurrent_runners`](configuration.md#global) counts the runners of GitHub and Gitea pools together. Many jobs of one can therefore take the places of the other. Among the Gitea pools, a free place goes to the oldest waiting job. If the users of the pools do not trust each other, set the limit to at least the sum of all `max_runners`, so that no pool can take the places of another.

## Labels and jobs

- A pool can run a job if it has every label of the job's `runs-on`, ignoring case.
- Labels of Gitea pools cannot contain `:` or `,`.
- If pools with different labels can run a job, arvm creates the runner for the one with the fewest labels that has an enabled pool. Gitea can still give the job to any runner that has its labels.
- A job without labels, or with labels that no pool has, stays queued in Gitea. arvm logs `No Gitea pool has the labels of a job` once for each set of labels, for up to 100 sets.
- Gitea cancels jobs that nothing starts, after 24 hours by default (`[actions] ABANDONED_JOB_TIMEOUT`).

## Job time limit

Keep the time limit of jobs in Gitea, `[actions] ENDLESS_TASK_TIMEOUT`, below 24 hours. Its default is 3 hours. Gitea does not reliably say whether a runner has a job. If arvm also cannot use Gitea's lists of jobs, it removes a runner that it has disabled once Gitea has said for 24 hours that the runner is not busy, which could end a longer job.

## Images

The [image requirements](backends.md#image-requirements) apply, with these differences for Gitea:

- **Tools:** `bash`, `curl`, `sha256sum` and `git` 2.34.1 or later. Many minimal images have no `git`. Install it in the image, or with [cloud-init](backends.md#installing-packages-with-cloud-init). `tar` is not needed to install the runner.
- **Runner:** arvm downloads [gitea-runner](https://gitea.com/gitea/runner) from `dl.gitea.com` into each instance and checks its checksum. Set [`gitea.runner_version`](configuration.md#gitea) to use another version than the one that arvm ships with. It exists for amd64, arm64, armv7 and armv6.
- **Runner in the image:** arvm downloads nothing if `gitea-runner/gitea-runner` in `/home/runner`, or in `/root` without that directory, already has the wanted version.
- **Node.js:** actions written in JavaScript need it. gitea-runner downloads it from `nodejs.org` by default, and uses the `node` on the `PATH` if that fails.
- **Actions:** jobs download the actions that they use from where Gitea's `[actions] DEFAULT_ACTIONS_URL` points, which is GitHub by default.
- **Docker:** Docker actions and jobs with `container:` need Docker in the instance, so set [`instance.nested: true`](nested-containers.md).

## Differences from GitHub

- **Service containers:** gitea-runner only starts the `services:` of a job that also has `container:`. A job that runs its steps directly on the instance gets none.
- **Delay:** arvm learns of a new job at its next request, so after up to [`gitea.poll_interval`](configuration.md#gitea), which is 10 seconds by default.
- **Jobs are not reserved:** if another runner of Gitea, or a second arvm server, takes a job, or a queued job is canceled, arvm's new runner waits for the next job with the same labels. Meanwhile it counts towards the limits.
- **Several servers:** arvm servers with the same labels in the same scope all create a runner for each job.
- **Runners that do not connect:** a runner counts as ready as soon as it was started. If it is not connected, arvm replaces it in its [regular checks](architecture.md#runners-that-do-not-connect) after a few minutes. That is not counted as a provisioning failure.
- **Removing runners:** before arvm removes a runner that may have a job, it disables the runner and reads Gitea's running jobs. This can take up to 2 minutes. If arvm cannot tell, the runner and its instance stay. See [Runners that may have a job](architecture.md#runners-that-may-have-a-job).
- **Job history:** a job that a waiting runner starts and finishes between two requests may be missing. Jobs have no link to their run, no `workflow` and no `assigned_at`.
- **Job log details:** [`global.job_log_details`](configuration.md#details-in-the-log-of-a-job) only applies to GitHub.

If a repository is deleted, or the token cannot see it anymore, arvm cannot ask for its jobs. Jobs of it whose runner arvm no longer has are completed without a result.

## Move a pool to another provider

A pool can move from GitHub to Gitea or back. Do it while the pool has no runners:

1. Disable the pool with [`arvmctl pool disable <pool-name>`](command-reference.md#pools), so that arvm creates no more runners.
2. Wait until `arvmctl runner list --pool <pool-name>` shows only idle runners. An idle runner can still take a job, so check at GitHub or Gitea that none runs on them, and delete each with `arvmctl runner delete <runner-id>`. Deleting a runner stops its job.
3. When the pool has no runners left, stop arvm. Change the pool's `provider`, and its labels if Gitea does not allow them, and start arvm again.
4. Run `arvmctl pool enable <pool-name>`.

If arvm restarts before step 3, the pool is enabled again. Set `enabled: false` on it to prevent that, and remove it in step 3.

To remove the `github` or `gitea` section, first move or remove all of its pools in this way, and wait until `arvmctl runner list` shows no runner with that `provider`. Set `provider` on the pools that stay. If you remove the `github` section, first delete the old [scale sets](architecture.md#scale-sets) with [`arvm scale-set prune`](command-reference.md#unused-scale-sets), which needs the section.

## Change the Gitea server or scope

Before you change `gitea.url` or `gitea.scope`, follow the same steps for all Gitea pools: disable them, delete their idle runners, and wait until `arvmctl runner list` shows no runner with the provider `gitea`. Then stop arvm, change the settings and the token, start arvm and enable the pools.

arvm does not notice this change by itself. With runners left, it no longer finds them and deletes their instances, which ends their jobs. The old registrations may stay listed in Gitea.

## Known limits

- If you remove a section while its runners are busy, they keep their instances, and count towards the limits, until you delete them.
- If you remove the `gitea` section while a runner has just taken a job, but arvm still has it as idle, arvm deletes its instance.
- If a pool moves from GitHub to Gitea while a runner of it is busy, that job may stay without a result in arvm's history.
- A runner can stay listed in Gitea, where you can delete it. That happens if arvm crashes right after it registered the runner, or if it cannot remove the registration after it deleted the instance. While Gitea cannot be reached, it tries for up to a day.

## Monitoring

[`/ready`](http-api.md#check-the-connection-to-github-and-gitea) and the [dashboard](dashboard.md) show whether arvm gets jobs from each provider that has pools. Gitea counts as answering for 3 minutes plus `gitea.poll_interval` after its last answer. After a failed request, arvm asks again after at most 10 seconds, and waits longer after several failures in a row. For an alert, see [Alert when Gitea does not answer](http-api.md#alert-when-gitea-does-not-answer).

## See also

- [Configuration](configuration.md#gitea) - every setting of the `gitea` section
- [Architecture](architecture.md#gitea) - how arvm follows Gitea's jobs and removes runners
- [Backends](backends.md) - images and settings for each backend type
