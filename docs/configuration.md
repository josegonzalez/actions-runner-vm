# Configuration

arvm reads one file of at most 1 MiB. Its extension selects the format: `.yaml`, `.yml`, `.toml` or `.json`. The setting names are the same in all three formats, and these docs use YAML.

arvm reads the file at startup, so restart it after a change. It can also [reload a few settings](#reload-settings-without-a-restart) while it runs. It refuses to start if the file has a mistake, such as an unknown setting. Check a file before you use it:

```bash
arvmctl config validate config.yaml
```

The errors have a line for each mistake, and do not show values such as keys and tokens:

```
Error: configuration invalid: 2 problems:
global.log_level: must be one of trace, debug, info, warn, warning, error, fatal
pools[0].max_runner: unknown setting, did you mean max_runners?
```

A mistake in the punctuation can make a part of a value look like a setting. arvm therefore does not show an unknown name that does not look like the name of a setting, and has its line in YAML files instead. It cannot recognize a short value in lowercase letters.

[`configs/config.example.yaml`](../configs/config.example.yaml) is a commented example that covers most settings.

## Rules for all settings

- **Names** must be spelled as they are here, also in upper and lower case. Unknown names are errors.
- **Empty settings** count as not set, so they get their default. That applies to `database:` without a value and to `log_level: ""`.
- **Text** that looks like a number, `true`, `false` or a date needs quotes, such as `labels: ["24.04"]`. In YAML, the `settings` of a backend do not need them.
- **Booleans** are `true` or `false`. YAML's `yes`, `no`, `on` and `off` are errors.
- **Numbers** must be whole.
- **YAML files** can have only one document. A `---` at the start and one at the end are fine, but anything after that is an error.
- **Large YAML files** have limits: 1000 settings in a section, and 4 MB of values that aliases repeat.
- **TOML files** can have names, tables and arrays that are nested 32 levels deep. The names of all settings, each with the names of its tables, can have about 32 MB together, where each level counts as 25 bytes more. No file with a normal number of settings comes close to that.

Top-level names that start with `x-` are ignored. Use them in YAML for anchors that several pools share:

```yaml
x-pool: &pool
  backend: orbstack-local
  max_runners: 4
  ephemeral: true

pools:
  - <<: *pool
    name: linux-22
    labels: [self-hosted, linux, ubuntu-22.04]
    instance:
      image: ubuntu:22.04
  - <<: *pool
    name: linux-24
    labels: [self-hosted, linux, ubuntu-24.04]
    instance:
      image: ubuntu:24.04
```

## Reload settings without a restart

`arvm serve` reads its file again when it gets the signal `SIGHUP`. With the [service](systemd.md):

```bash
sudo arvmctl config validate /etc/arvm/config.yaml
sudo systemctl reload arvm
journalctl -u arvm -n 20
```

Without it, send the signal with `kill -HUP` and the process ID of arvm. These settings can be reloaded:

| Section | Settings | Applies |
|---------|----------|---------|
| `global` | `log_level` | At once |
| `global` | `max_concurrent_runners` | Within about 10 seconds, for new runners |
| `global` | `fast_refill` | At once |
| `pools` | `max_runners`, `min_runners` | Within about 10 seconds, for new runners |
| `pools` | `keep_failed` | Within about a minute, also for a machine that is already kept |
| `pools` | `price_per_minute` | At once, also for older jobs |
| `logging` | `retention_days` of `runner_logs` and `job_history` | At the next cleanup, once an hour |

- **All or nothing:** if the file has a mistake, or if any other setting changed too, nothing changes. The log says why, and names the settings that need a restart. Adding, removing or renaming a pool or a backend needs one too.
- **Check the log:** `systemctl reload` only sends the signal, so it also reports success if arvm refuses the file. The log has each changed setting with its old and new value if `log_level` is `info` or lower, before or after the reload. With `warn` or `error` both times, no message means that it worked, since these levels still log a refused file. `fatal` logs neither.
- **The file** must be a regular one, or a link to one. If arvm was started with a pipe, it refuses to reload. If reading takes longer than 10 seconds, for example since a network folder does not answer, the log says so, and no other reload starts before that ends.
- **Lower limits** stop no job and delete no runner. Runners above them stay until they have had a job, or until you delete them.
- **Pools that a command disabled** stay disabled, and a [pause](command-reference.md#pause) goes on.
- **Other files** that the configuration names, such as the private key, certificates or the Gitea token, are not read again and need a restart. `user_data`, `setup_script` and the [hooks](#variables-and-hooks) need neither, since arvm reads them for each runner or base.
- **In a terminal,** this signal means that the terminal was closed, so arvm shuts down instead. With `nohup`, it ignores the signal.

## Editor support

A [JSON Schema](https://json-schema.org/) describes every setting. Editors that support it complete names, show descriptions and defaults, and mark mistakes. Name the schema in the first line of the file, or in JSON as the first setting:

| Format | Line |
|--------|------|
| YAML | `# yaml-language-server: $schema=<url>` |
| TOML | `#:schema <url>` |
| JSON | `"$schema": "<url>"` |

Use one of these for `<url>`:

- **A release:** `https://github.com/josegonzalez/actions-runner-vm/releases/download/<tag>/config.schema.json`. The tag is `v` and the version that `arvm version` prints, such as `v0.2.0`. Releases from before arvm had a schema do not have the file.
- **The `main` branch:** `https://raw.githubusercontent.com/josegonzalez/actions-runner-vm/main/configs/config.schema.json`.
- **Your version, without network access:** the path of a file that you write with `arvmctl config schema > config.schema.json`.

arvm itself always uses the schema that is built into it, and ignores this line. Some mistakes are only found by `arvmctl config validate`, such as a pool that names a missing backend.

## Where arvm looks for the file

Without `--config`, arvm uses the first of these directories that has a `config.yaml`, `config.yml`, `config.toml` or `config.json`:

1. `$XDG_CONFIG_HOME/arvm`, the user's config directory. It is `~/.config/arvm` if the variable is not set, on macOS too.
2. `/etc/arvm`.

arvm exits with an error if that directory has more than one of these files. It does the same if the file or a directory cannot be read, instead of going on to the next directory.

The location of the file also decides the [default data directory](#data-directory).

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
| `log_level` | `info` | `trace`, `debug`, `info`, `warn`, `error` or `fatal`, in lowercase. `warning` is the same as `warn`. |
| `data_dir` | [Depends on the file](#data-directory) | Where arvm keeps its state, [downloaded runners](backends.md#downloads-of-the-runner) and [actions](#actions-on-the-host). |
| `max_concurrent_runners` | `50` | Maximum runners across all pools, of GitHub and [Gitea](gitea.md#the-shared-limit) together. Jobs above the limit wait on GitHub or Gitea. |
| `dispatch_concurrency` | `50` | How many runners are provisioned at once. Lower it if many instances booting together overload the host. Runners that wait for a [base](orbstack.md#cloning-runners-from-a-base) to be built count too, so a low value can delay other pools. |
| `fast_refill` | `true` | Create a missing runner [as soon as another one is deleted](#replacing-runners), instead of up to 10 seconds later. |
| `runner_version` | Pinned per release | The [Actions runner](https://github.com/actions/runner/releases) version to install, such as `2.339.1`. GitHub stops sending jobs to [versions that are too old](#old-runner-versions), so prefer updating arvm over pinning this for long. A runner in the image is only used if it [has this version](backends.md#images-that-contain-the-runner). |
| `job_log_details` | `false` | Show the pool and the image of a runner in the [log of its job](#details-in-the-log-of-a-job) on GitHub. |
| `cached_actions` | None | Public actions, such as `actions/checkout@v5`, that arvm downloads once and copies into each instance. See [Actions on the host](#actions-on-the-host). |

A configuration needs a [`github`](#github) section, a [`gitea`](#gitea) section or both.

### Replacing runners

arvm looks for missing runners when it learns of new or finished jobs, and every 10 seconds. By default, it also does so as soon as one of these happens:

- A runner without a job is being deleted, for example with `arvmctl runner delete`.
- The instance of a runner is gone, so that its place under `max_runners` and `max_concurrent_runners` is free.

This matters most if jobs wait for a free place. In a test with simulated jobs, where a pool with `max_runners: 1` needed 2 seconds to delete an instance, the next runner started 2 seconds after the end of a job instead of 6.5 seconds on average. The number of requests to GitHub was the same.

Limits, disabled pools, a pause and the [delay after failures](multiple-hosts.md#how-jobs-are-shared) apply as always. If the runner may have had a job whose end GitHub or Gitea has not reported yet, arvm waits for that or for the next regular check, since it could otherwise create a runner that nobody needs.

Set `fast_refill: false` if deleting an instance slows the host down so much that a new one should rather start later. That is usually the case then, but not at a fixed time.

### Details in the log of a job

The log of a job on GitHub shows only the name of its runner. With `job_log_details: true`, the step "Set up job" also has a group `arvm` with the runner's pool and image:

```
arvm
  Pool: linux-runners
  Image: images:ubuntu/22.04
```

**Everyone can read the logs of a public repository.** arvm therefore leaves out what could name a host:

| Backend | Configured image | Shown |
|---------|------------------|-------|
| All | A path that starts with `/`, `.` or `~`, or a name that ends in `.ext4` | No image |
| `docker`, `firecracker` | `registry.example.com:5000/team/image:1` | `team/image:1`, without the registry |
| `incus-vm`, `incus-container`, `lxd` | `pi1:base` | `base`, without the remote. `images`, `ubuntu`, `ubuntu-daily`, `ubuntu-minimal` and `ubuntu-minimal-daily` are public and stay. |
| `orbstack` | `ubuntu:24.04` | `ubuntu:24.04` |

arvm also shows no image if another registry can follow the first one, as in `proxy.example.com/registry.example.com/image`, if it is longer than 255 characters, or if it has other characters than letters, digits and `._-/:+`, except for a digest such as `@sha256:...`.

The names of pools and the rest of an image's name are shown as they are, so check them before you turn this on. The runner's name has the pool's name in it in any case, but shortened if it is long.

arvm writes the details to the file `.setup_info` in the runner's directory, and replaces one that the image already has. If that fails, the runner starts without them. Runners for Gitea do not show details.

### Actions on the host

Each job runs in a new instance, which downloads the actions of its workflow again. If one of the downloads fails, so does the job. arvm can keep the files of actions that you use often and copy them into each instance:

```yaml
global:
  cached_actions:
    - actions/checkout@v5
    - actions/setup-node@v5
    - docker/build-push-action@v6
```

- **Entries:** `owner/repository@reference`, where the reference is the tag, branch or full commit that the workflows use. Leave out a path, so `github/codeql-action@v3` is for `github/codeql-action/init@v3`. arvm does not look into composite actions, so list the actions that they use too.
- **Backends:** only those on arvm's own host, as for [downloads of the runner](backends.md#downloads-of-the-runner). On others, jobs download the actions. If no GitHub pool has a backend on this host, arvm logs a warning. Runners for Gitea do not use the files.
- **Only public repositories on github.com:** arvm downloads the files without signing in. With GitHub Enterprise Server, a job only uses a file if the server has the same commit.
- **New versions:** arvm looks for a new commit of each tag and branch at startup and once a day. For each job, the runner asks GitHub for the commit and downloads the action if arvm has another one, so a job never gets an old version. As without arvm, a tag or branch can be moved to other code. If you don't want that, use full commits in the workflows.
- **Tag and branch with the same name:** if they have different commits, arvm logs a warning and does not use the entry. List the commit instead.
- **Failures:** arvm logs a warning and tries again after 5 minutes, then less and less often, at least every 6 hours. Runners do not wait for downloads, and start without the files that are missing. A repository that does not exist and a private one look the same to arvm.
- **Files:** they are in the directory `actions` in the [data directory](#data-directory), which must exist. arvm downloads them again after each start. It refuses files of more than 200 MB, and those that would leave less than 1 GB free. If copying them into an instance takes longer than a minute, the runner starts without them. With Firecracker, they go over the network of the instance, so a low `instance.network_mbit_per_second` can be the reason. Files that are too large for that delay each runner by a minute, so list fewer actions then.
- **Your own directory:** the instances get the files in `/opt/arvm/actions`, and the variable `ACTIONS_RUNNER_ACTION_ARCHIVE_CACHE` tells the runner so. If the image, its `/etc/environment`, the file `.env` in the runner's directory or [`instance.env`](#variables-and-hooks) sets the variable, that value counts.

The runner still needs a connection to GitHub, also to look up the commits. Jobs still download Docker images of actions, and what actions download themselves, such as Node for `actions/setup-node`.

### Old runner versions

Runners do not update themselves, since each one would have to download the update before its only job. The version that arvm installs is therefore the one that runs. According to [GitHub's documentation](https://docs.github.com/en/actions/reference/runners/self-hosted-runners), such a runner must be updated within 63 days after a newer version is available, or it gets no jobs. For GitHub Enterprise Server, it is [30 days](https://docs.github.com/en/enterprise-server@latest/actions/reference/runners/self-hosted-runners). This can be earlier for critical security updates.

Security fixes of the runner also only arrive with a new version of arvm, or with a new `runner_version` if you set it. Update regularly, and do not wait for the warning below.

At startup and once a day, arvm asks GitHub when it stops accepting the installed version. It logs a warning in the last two weeks before that date, and an error after it:

```
GitHub stops accepting Actions runner 2.339.1 on 2026-12-31. Update arvm, or global.runner_version if you set it
```

If GitHub answers that it does not know the version or the scope, arvm cannot warn you, and only asks again after a restart. On github.com and `ghe.com`, it logs a warning, since the app may lack one of its [permissions](getting-started.md#create-a-github-app) or access to `github.scope`. GitHub Enterprise Server does not document this request, so arvm only logs a message with the level `info` there.

### Data directory

The default of `data_dir` depends on where the configuration file is, and not on the user that runs arvm. It makes no difference whether arvm found the file or got it with `--config`.

| Configuration file | Default `data_dir` | If it is missing |
|--------------------|--------------------|------------------|
| Directly in the user's config directory | `$XDG_DATA_HOME/arvm`, or `~/.local/share/arvm` if the variable is not set | `arvm serve` and `arvm token create` create it with mode 0700, if the database or a Firecracker backend uses it. `arvm token create` does not when it runs as root. |
| Anywhere else | `/var/lib/arvm` | arvm fails. |

A directory that you set with `data_dir` must already exist and be writable. The example above has the value for a [service](systemd.md).

`XDG_CONFIG_HOME` and `XDG_DATA_HOME` are ignored if they are empty or a relative path. Commands only use the same file and database if they run with the same `HOME`, `XDG_CONFIG_HOME` and `XDG_DATA_HOME`. That may not be the case with `sudo`, or if your shell profile sets a variable that a LaunchAgent does not see. Run `arvm token` as the server's user with the same variables, or pass `--config` and set an absolute `data_dir`.

**Running arvm as root:** set an absolute `data_dir` in a configuration that root uses. If `sudo` keeps the `HOME` of the user who calls it, that user decides which configuration root finds. Even with `--config /etc/arvm/config.yaml`, a `~/.config/arvm` that is a symlink to `/etc/arvm` moves the default data directory into that user's home. When you type the command yourself, use `sudo -H`. Rules in sudoers cannot rely on that, since the caller can leave it out. They should include `--config` in the command and set `always_set_home`, and must not keep `XDG_CONFIG_HOME` or `XDG_DATA_HOME` or allow `SETENV`.

## GitHub

This section says who arvm signs in as on GitHub and where its runners are registered. Leave it out if you only use [Gitea](#gitea). See [Create a GitHub App](getting-started.md#create-a-github-app) for the credentials.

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
| `private_key_path` | | Path to the app's private key in PEM format. Either this or `private_key` is required. systemd can [keep the key encrypted](systemd.md#encrypt-the-private-key). |
| `private_key` | | The key itself. It takes precedence over `private_key_path`, and makes the whole file a secret. |
| `scope.type` | Required | `organization` or `repository`. Read [Changing the server](#changing-the-server) before you change the scope. |
| `scope.name` | Required | The organization's name, or `owner/repo`. |
| `api_url` | github.com | API address of a GitHub Enterprise Server, such as `https://github.mycompany.com/api/v3`. See [Changing the server](#changing-the-server). |
| `scale_set_prefix` | `arvm` | Start of the names of the [scale sets](architecture.md#scale-sets) arvm creates. |

**Several arvm servers:** give each server in the same scope its own `scale_set_prefix`. With the same prefix and labels they use the same scale set, which only accepts one connection, and all but one server receive no jobs.

**Changing the prefix or a pool's labels:** arvm then creates new scale sets, and jobs that wait for the old ones no longer run. Let queued jobs finish first, and [delete the old scale sets](command-reference.md#unused-scale-sets) afterwards.

**GitHub Enterprise Server:** pools with more than one label need version 3.18 or later. Versions 3.18 to 3.20 also need a [feature flag](https://github.com/actions/scaleset#github-enterprise-server).

### Changing the server

A runner belongs to the server that it registered with. arvm remembers that server in its database, and refuses to start with another one while it still has runners of the old one:

```
github.api_url changed from github.com to github.example.com, but 2 runners still belong to github.com. Start arvm with the old address, run arvmctl pause --wait until they are gone, and run arvmctl resume after the change
```

Nothing is deleted then, and arvm starts again with the old address. Only the host and the port count, so another spelling of the same address is no change. A server with a new host name is another one for arvm, even if it knows the runners.

**After an upgrade** from a version of arvm without this check, start arvm once with the old address before you change it. The first start stores the address that it finds, so arvm cannot notice a change that comes with the upgrade. It then deletes runners that have a job, and jobs from before the change link to the new server, where the run is missing or another one.

To change the server without losing jobs:

1. With the old address, run [`arvmctl pause --wait`](command-reference.md#pause). It returns once all jobs are done and their runners are gone.
2. Stop arvm. Change `api_url`, the credentials and the scope, and start it again.
3. Run `arvmctl resume`.

Jobs from before the change stay in the job list, but no longer link to their run. Those without an end get the status [`unknown`](architecture.md#jobs-without-an-end). That stays so if you change the address back.

**If the old server is gone,** arvm never learns that a job ended. Start arvm with the old address, run `arvmctl pause`, and delete the runners with `arvmctl runner delete` once their jobs may end. This also works if the old credentials are gone, since `private_key_path` then only has to name a valid private key. Create one that is used for nothing else:

```bash
openssl genrsa -out unused.pem 2048
```

The old server refuses it, and arvm keeps the runners after such an error. Do not use the key of the new app with the old address, since arvm would send logins signed with it to whoever answers there.

Runners that stay `terminating` because the old server cannot be reached, although their instance is gone, do not keep you from changing the server. Neither do runners whose job is over, such as those with a [kept machine](#keep-the-machine-of-a-failed-job).

**Changing the scope:** follow the same steps before you change `github.scope`. arvm does not notice that change. It deletes the runners of the old scope, also those that have a job.

**After a downgrade,** do not change the server. Versions of arvm without this check do not update the remembered server, so the error would later name the wrong one.

## Gitea

This section says which [Gitea server](gitea.md) arvm gets jobs from and where its runners are registered. Leave it out if you only use GitHub.

```yaml
gitea:
  url: https://gitea.example.com
  token_path: /etc/arvm/gitea-token
  scope:
    type: organization
    name: my-org
```

| Setting | Default | Description |
|---------|---------|-------------|
| `url` | Required | Address of the Gitea server, `http` or `https`, without credentials, a query or a fragment. arvm and its instances must reach it. |
| `token_path` | | Path to a file with the [access token](gitea.md#create-an-access-token). Either this or `token` is required. arvm reads it at startup. systemd can [keep it encrypted](systemd.md#encrypt-the-private-key). |
| `token` | | The token itself. It takes precedence over `token_path`, and makes the whole file a secret. |
| `scope.type` | Required | `instance`, `organization` or `repository`. Read [Change the Gitea server or scope](gitea.md#change-the-gitea-server-or-scope) before you change the scope. |
| `scope.name` | | The organization's name, or `owner/repo`. Required, except with `instance`, where it must not be set. |
| `poll_interval` | `10s` | Time between two requests for jobs, above zero, such as `30s` or `1m`. |
| `runner_version` | Pinned per release | The [gitea-runner](https://gitea.com/gitea/runner/releases) version to install, such as `6.2.1`. |

`arvmctl config validate` does not read the file at `token_path`.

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
| `settings` | None | Options that depend on the type. See the page of each backend: [Orbstack](orbstack.md#isolated-machines), [Incus](incus.md), [LXD](lxd.md), [Docker](docker.md) and [Firecracker](firecracker.md). |
| `clone.enabled` | `false` | Clone runners from a prepared base, so that they start faster. Only for `orbstack`. See [Cloning runners from a base](orbstack.md#cloning-runners-from-a-base). |
| `clone.base_max_age` | `7d` | Age after which a base is rebuilt, such as `12h` or `7d`. |
| `min_free_disk_gb` | `0` | Create no runners on the backend while less disk space is free, in GB of 1024 MB. `0` turns the check off. Only for `orbstack`. See [Free disk space](orbstack.md#free-disk-space). |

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
| `provider` | See below | Where the jobs of the pool come from: `github` or `gitea`. The section of that name must be there. Without the setting, a pool belongs to Gitea if there is only a `gitea` section, and to GitHub otherwise. [Set it on each pool](gitea.md#github-and-gitea-together) if both sections are there. |
| `backend` | Required | Name of the backend to use. |
| `labels` | Required | Labels that jobs can ask for. Pools with the same provider and labels [share jobs](multiple-hosts.md). Those of Gitea pools cannot contain `:` or `,`. |
| `max_runners` | `10` | Maximum runners in the pool. |
| `min_runners` | `0` | Runners kept waiting for a job, so that it starts without delay. They count towards `max_runners`. |
| `max_job_time` | No limit | How long a job may run, such as `8h` or `1d12h`, at least `1m`. arvm then stops the job and deletes its runner. See [Job time limit](#job-time-limit). |
| `keep_failed` | Off | How long to keep the machine of a failed job, such as `30m`, from `1m` to `24h`. Not for pools that run code from strangers. See [Keep the machine of a failed job](#keep-the-machine-of-a-failed-job). |
| `price_per_minute` | None | What a minute costs on the runner that this pool replaces, such as `0.006`, from `0` to `1000000`. See [Estimated costs](#estimated-costs). |
| `enabled` | `true` | Whether arvm creates runners in the pool. With `false`, the pool is as after [`arvmctl pool disable`](command-reference.md#pools): it gets no new runners, and those without a job are removed. `arvmctl pool enable` and `disable` win over this setting until you change it. An empty value counts as not set, so the pool is enabled. The rest of its settings must still be valid. |
| `ephemeral` | `false` | Has no effect other than a warning at startup unless it is `true`. Runners are always deleted after one job. |
| `instance.image` | Required | Image to create instances from. Its format depends on the backend. |
| `instance.arch` | `amd64` | Architecture. Only Orbstack uses it. |
| `instance.cpus` | Backend default | Number of CPUs. |
| `instance.memory_mb` | Backend default | Memory in MB. |
| `instance.disk_gb` | Backend default | Disk size in GB. Docker ignores it. See [Resource limits](backends.md#resource-limits). |
| `instance.disk_mb_per_second` | No limit | Most data that a runner reads or writes on its disk, in MB per second. For the Incus types, LXD and Firecracker. With `incus-container`, not with a `zfs` storage pool. See [Disk and network speed](backends.md#disk-and-network-speed). |
| `instance.network_mbit_per_second` | No limit | Most data that a runner sends or receives, in Mbit per second, at most `34000`. For the Incus types, LXD and Firecracker. See [Disk and network speed](backends.md#disk-and-network-speed). |
| `instance.network` | Backend default | Network that the runners use, which must exist on the backend's host. For the Incus types, LXD and Docker. It must not start with `-` or contain `:`. See [Networks and profiles](backends.md#networks-and-profiles) and [Docker's networks](docker.md#network-and-limits-of-docker-containers). |
| `instance.profiles` | `default` | Profiles that the runners get instead of the default one, for the Incus types and LXD. Later ones win. They must not be empty, start with `-`, contain `:` or be listed twice. A profile can remove the isolation of the runners, and arvm does not check that. See [Networks and profiles](backends.md#networks-and-profiles). |
| `instance.pids_limit` | No limit | Most processes and threads in a runner's container. Only for Docker with Sysbox. See [Network and limits of Docker containers](docker.md#network-and-limits-of-docker-containers). |
| `instance.shm_mb` | `64` | Size of `/dev/shm` in MB. Only for Docker with Sysbox. See [Network and limits of Docker containers](docker.md#network-and-limits-of-docker-containers). |
| `instance.user_data` | None | Path of a cloud-init file that sets up each runner, or the base it is cloned from. The image must contain cloud-init. Docker ignores it. See [Installing packages with cloud-init](backends.md#installing-packages-with-cloud-init). |
| `instance.setup_script` | None | Path of a script that prepares container images and tools. arvm runs it as root in each runner, or in the base it is cloned from, after Docker and the runner are installed. Every job can read what it writes. See [Preparing images and tools](backends.md#preparing-images-and-tools). |
| `instance.user` | `runner` | User that runs jobs, with `sudo` and access to Docker. arvm creates it if needed. With `root`, jobs run as root. At most 32 lowercase letters, digits, `_` and `-`, starting with a letter or `_`. See [The user that runs jobs](backends.md#the-user-that-runs-jobs). |
| `instance.env` | None | Environment variables for all jobs of the pool. Not for secrets. See [Variables and hooks](#variables-and-hooks). |
| `instance.job_started_hook` | None | Path of a bash script that runs before each job. Only for GitHub. See [Variables and hooks](#variables-and-hooks). |
| `instance.job_completed_hook` | None | Path of a bash script that runs after each job. Only for GitHub. |
| `instance.nested` | `false` | Install Docker in the instance. See [Nested containers](nested-containers.md). |
| `instance.docker_mirror` | None | Address of a registry mirror for Docker Hub, such as `http://192.168.1.20:5000`, which Docker in the instance uses. It must start with `http://` or `https://`, and have no credentials, query or fragment. See [Registry mirror](nested-containers.md#registry-mirror). |

arvm logs a warning at startup for each pool that sets an instance setting its backend ignores.

### Variables and hooks

**Every job of the pool can read all variables and both scripts**, including the jobs of pull requests, and GitHub does not hide the values in logs. Do not put secrets there. Use the secrets of GitHub or Gitea for them.

```yaml
pools:
  - name: linux-x64
    backend: incus-vms
    labels: [self-hosted, linux, x64]
    instance:
      image: images:ubuntu/24.04
      env:
        NPM_CONFIG_REGISTRY: http://192.168.1.20:4873
        TZ: Europe/Berlin
      job_started_hook: /etc/arvm/job-started.sh
      job_completed_hook: /etc/arvm/job-completed.sh
    max_runners: 4
    ephemeral: true
```

`env` sets variables for the runner and the steps that it runs, including actions and hooks:

- **Order:** a variable in `env` replaces one of the instance and of [`/etc/environment`](backends.md#variables-and-the-tool-cache). A file `.env` in the directory of GitHub's runner wins over `env`, and the `env` of a workflow wins over all of them.
- **`PATH`:** arvm only adds the directories that are missing, in front of the others.
- **Values** reach the jobs as they are written, so nothing such as `$HOME` is expanded. They cannot have line breaks, and can have at most 100 KiB each and 1 MiB together with the names. TOML and JSON need quotes around numbers, `true` and `false`.
- **Names** have only letters, digits and `_`, and do not start with a digit. arvm refuses those that it, the runner or bash need, such as `HOME`, `UID` or `ACTIONS_RUNNER_INPUT_JITCONFIG`, and names the reason.
- **Not everywhere:** steps of a job with `container:` do not get the variables, and neither do `setup_script`, `user_data` and arvm's own downloads. If those need variables, for example for a proxy, write them to `/etc/environment` with [`user_data`](backends.md#installing-packages-with-cloud-init).

The hooks are for GitHub's runner. arvm refuses to start if a pool for Gitea has one.

- **How they run:** arvm copies each script to `/opt/arvm` in the instance, and the runner runs it with `bash -e` as the [user that runs jobs](backends.md#the-user-that-runs-jobs), so it needs `sudo` for what only root may do. Its output is in the log of the job, under "Set up runner" or "Complete runner".
- **Failures:** if a hook ends with an exit code other than 0, the job fails. There is no time limit for hooks other than that of the job.
- **No protection:** the hook before the job runs before its steps, but later steps can change the other hook and everything else in the instance. Hooks are a convenience, and not a check that jobs of strangers cannot avoid.
- **The files** must be regular ones of at most 1 MiB with Unix line endings. arvm refuses to start if it cannot use one, and reads them again for each runner. Only root and the user that runs arvm should be able to write to them and their directories.

A change to `env` or to the path of a hook needs a restart, and no new [base](orbstack.md#cloning-runners-from-a-base). Runners that wait for a job keep the old variables and hooks until they are replaced. To replace one at once, delete it with [`arvmctl runner delete`](command-reference.md#runners), which also stops a job that it got meanwhile.

### Estimated costs

arvm adds up the minutes that the jobs of each repository used, for the [dashboard](dashboard.md#usage), [`arvmctl usage`](command-reference.md#usage) and the [API](http-api.md#usage-fields). With `price_per_minute`, it also estimates what these jobs would have cost elsewhere:

```yaml
pools:
  - name: linux
    backend: orbstack-local
    labels: [self-hosted, linux, x64]
    instance:
      image: ubuntu:22.04
    # What a minute costs on the GitHub runner that this pool replaces
    price_per_minute: 0.006
```

arvm has no built-in prices, since GitHub changes them and only you know which of its runners a pool replaces. See GitHub's [price list](https://docs.github.com/en/billing/reference/actions-runner-pricing), whose prices are in US dollars. arvm shows no currency. `0` means that the pool costs nothing. Without the setting, it has no cost.

- **It is a rough estimate, not a saving.** It leaves out the minutes that your plan includes, your own hardware and electricity, and that a job can be faster or slower on other runners.
- **It can be far too high for public repositories.** GitHub's standard runners are free for them, but its larger ones are not. arvm does not know whether a repository is public.
- **Minutes:** each job is rounded up to a whole minute for the cost, as GitHub does. The price of today applies to all jobs, also to older ones. A pool that is no longer in the configuration has no cost.
- **Only the last runner counts.** If a job started again on another runner, the time on the first one is missing.
- **Some jobs have no duration.** They are counted, but have no minutes: those whose start or end arvm does not know, and those that end before they start. Jobs from before arvm stored the start that the provider reports are slightly off.
- **It reaches as far back as the job history,** 30 days by default. See [Storage](#storage) to keep jobs longer.

### Pool names

Each runner is named `arvm-<pool>-<id>`, where `<id>` is 8 characters, and its instance and hostname take the same name. A pool name therefore adds 14 characters to reach the instance name limit of its backend. arvm refuses to start when a pool name breaks the rule of its backend, and names the pool, the backend and the rule in the error.

| Backend type | Allowed characters | Longest pool name |
|--------------|--------------------|-------------------|
| `incus-vm`, `incus-container`, `lxd` | Letters, digits and `-` | 49 |
| `docker` | Letters, digits, `_`, `.` and `-` | 50 |
| `orbstack` | Letters, digits, `.` and `-` | 49 |
| `firecracker` | Lowercase letters, digits and `-` | 49 |

A pool name can never contain `/` or be `.` or `..`, since the [HTTP API](http-api.md) takes pool names in its paths. Since runner names start with `arvm-` and end with the id, a pool name may start with a digit or `-` and end with `-`.

### Job time limit

`max_job_time` keeps a job that hangs from occupying a place in the pool for days. A workflow can set `timeout-minutes` as high as it wants, and GitHub only stops a job on a self-hosted runner after five days.

```yaml
pools:
  - name: linux-x64
    backend: incus-vms
    labels: [self-hosted, linux, x64]
    instance:
      image: images:ubuntu/24.04
    max_job_time: 8h
```

- **What counts:** the time since arvm heard that the job started. It includes all steps, but not the time in the queue or for creating the runner. A restart of arvm does not reset it, and the time in which the host sleeps counts too.
- **When:** arvm checks every minute, so a job may run up to a minute longer.
- **What happens:** arvm [asks the runner to stop](architecture.md#jobs-that-run-too-long). The job then ends on GitHub with `The runner has received a shutdown signal`, or as canceled on Gitea. arvm cannot show its own reason there. The [logs of the runner](http-api.md#runner-logs) in arvm and the log of arvm have it. If the job has not ended two minutes later, arvm deletes the instance.
- **Other limits:** it is a safety net and does not replace `timeout-minutes`, which stops a job more cleanly and says why in its log. The lower of the two applies. GitHub's default for `timeout-minutes` is 6 hours, so choose more than that unless all workflows are known to be shorter.
- **Changes:** a new value also applies to jobs that already run, once arvm has restarted with it.

### Keep the machine of a failed job

When a job fails and its log does not say why, `keep_failed` leaves you its machine to look into. It is off by default, and arvm then deletes the machine as soon as the job ends.

Before you turn it on:

- **Processes of the job keep running,** with their access to the network, until the machine is deleted.
- **Secrets stay on the disk until then,** also if the machine is stopped: the code that was checked out, files that a step wrote, and logins such as that of `docker login`. Everyone who can use the backend on its host can read them.
- **Do not use it for pools that run code from strangers,** such as pull requests from forks. A job can fail on purpose and leave a process running, which then has the machine and its network for the whole time.
- **A kept machine takes a place** in `max_runners` and `max_concurrent_runners`, as well as its memory and disk. With `max_runners: 1`, the pool runs no jobs until the machine is deleted. arvm warns at startup and after a reload, and [`arvm doctor`](command-reference.md#check-the-setup) too, if kept machines can take all places. arvm does not check whether there is enough free disk space.

```yaml
pools:
  - name: linux
    backend: incus-local
    labels: [self-hosted, linux, x64]
    instance:
      image: images:ubuntu/24.04
    max_runners: 4
    keep_failed: 30m
```

- **Which jobs:** those with the result `failed`. The machines of jobs that were canceled, skipped, abandoned or [stopped by arvm](#job-time-limit) are deleted as usual. So is a machine if arvm does not learn how its job ended.
- **While the result is missing:** GitHub and Gitea forget a runner when its job ends, and arvm can notice that before it gets the result. If the pool has `keep_failed`, arvm then keeps the machine of a busy runner for at least 2 minutes, on Gitea also until it has asked for the jobs once more and got an answer about this one. It takes longer while they do not answer, but never longer than `keep_failed`. Without `failed` by then, it deletes the machine.
- **Very short jobs on Gitea:** if a job starts and fails between two requests of arvm, its machine can be deleted, since arvm does not know of the job yet. A shorter [`gitea.poll_interval`](#gitea) makes that rarer.
- **One for each pool:** the first machine stays. While a pool keeps one, arvm deletes the machines of other failed jobs.
- **How long:** the time counts from the end of the job. arvm checks every minute. The machine stays longer while arvm is stopped or cannot reach its host. If arvm is not going to run any more, delete the machine first.
- **Removed backend:** if the backend is removed from the configuration, the machine stays on its host with what is on its disk. Delete it by hand, or add the backend again and run [`arvm instance prune`](command-reference.md#leftover-instances).
- **Find it:** the runner has the [state](architecture.md#runner-states) `kept`, and `kept_until` in the [HTTP API](http-api.md) and the [dashboard](dashboard.md) says when it is deleted. `arvmctl runner list --state kept` lists all of them. The log of arvm has the name of the instance, its backend and the command for a shell.
- **Look into it:** [`arvm shell <id>`](command-reference.md#open-a-shell-in-a-runner) on the host of the server opens a shell as root. An open shell does not make arvm keep the machine longer. The job's files are in `_work` in the runner's directory. The runner does not start again, since GitHub or Gitea has removed it.
- **Delete it early:** `arvmctl runner delete <id>`, or the dashboard. The next failed job is kept then.
- **Changes:** a new value applies after a [reload](#reload-settings-without-a-restart) or restart, also to a machine that is already kept. If the pool is [disabled](command-reference.md#pools) or no longer in the configuration, or if `keep_failed` is not set any more, arvm deletes the machine at the next check. A [pause](command-reference.md#pause) does not do that.
- **Restarts:** a restart of arvm does not change how long a machine is kept. If the host restarts or the machine stops, arvm does not start it again. On Orbstack, `arvm shell` does.
- **After a downgrade** to a version of arvm without this setting, arvm does not delete kept machines by itself. `arvmctl runner delete` still works.

## API

The [HTTP API](http-api.md) is how `arvmctl` reaches the server. The same address can serve the [web dashboard](dashboard.md).

```yaml
api:
  listen: 127.0.0.1:8443
  auth:
    mode: required
  tls:
    enabled: true
    cert_file: /etc/arvm/server.crt
    key_file: /etc/arvm/server.key
  dashboard:
    enabled: true
```

| Setting | Default | Description |
|---------|---------|-------------|
| `listen` | `127.0.0.1:8443` | Address and port. Read about [authentication](http-api.md#authentication) before using anything but localhost, and on a Mac also about [jobs that can reach localhost](http-api.md#jobs-on-a-mac). |
| `allowed_hosts` | None | Host names, besides `localhost`, that [requests without a token](http-api.md#requests-without-a-token) can use to reach arvm over plain HTTP. Give names without a scheme, port, path or `*`, such as `runner-host`. IP addresses always work. |
| `auth.mode` | `optional`. On a Mac `required`, unless all backends are [isolated Orbstack machines](http-api.md#jobs-on-a-mac) | When requests need a token: `none`, `optional` or `required`. Only `required` [protects the API](http-api.md#authentication). It needs a [token](http-api.md#create-the-first-token). |
| `tls.enabled` | `false` | Serve HTTPS. Without it, tokens can be read on the network. |
| `tls.cert_file`, `tls.key_file` | None | Certificate and key, needed when TLS is enabled. |
| `dashboard.enabled` | `false` | Serve the [web dashboard](dashboard.md) at `/`. It follows `auth.mode` and token scopes like the API. |

## Notifications

arvm can send a message when it has a problem that keeps jobs from running. Without this setting, it sends nothing.

```yaml
notifications:
  webhook_url: https://hooks.slack.com/services/<your-webhook>
```

The address is a secret, so keep the file private. See [Messages about problems](notifications.md) for Slack, Discord, a test, and what arvm reports.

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
| `database.path` | `<data_dir>/state.db` | Path of the database. The example above has the value for a service. |
| `logging.runner_logs.retention_days` | `7` | Days to keep the [logs of runners](http-api.md#runner-logs). |
| `logging.job_history.retention_days` | `30` | Days to keep completed jobs, and events such as runner failures. |

arvm deletes older data when it starts, and then every hour. `0` means the default, and negative values are rejected.

- The [usage of repositories](#estimated-costs) is added up from the jobs, so a report reaches as far back as `job_history.retention_days`. To see a longer time, raise it before you need it, since deleted jobs do not come back. arvm then also keeps the events longer, and the names of repositories, workflows and jobs. A job takes about 0.5 KB, so 100,000 jobs take about 50 MB. Reports and the job list also take longer then.
- A job whose completion arvm missed is deleted once its runner is gone and it started longer ago than the job history retention, but at least five days ago. That is how long GitHub lets a job run.
- Only one server can use a database. `arvm serve` locks a file next to it, such as `state.db.lock`, and exits if another server has the lock. The lock ends with the server, also after a crash. The file stays, and you should not delete it while arvm runs. Commands such as `arvm token create` work while the server runs.
- If the file system does not support locks, as some network file systems do not, arvm logs a warning and starts. Make sure yourself that no other server uses the database.
- Any local user who can read the lock file can lock it too, and so keep arvm from starting. Keep the directory of the database private. arvm creates the default one of a user with mode 0700, but not `/var/lib/arvm`, so [set its mode](systemd.md#install-the-service) when you create it.
- arvm keeps the database private. It is not encrypted, and has names of repositories and jobs, and output of scripts and runners. A new one has mode 0600. When `arvm serve`, `arvm token` or `arvm shell` opens an existing one, arvm removes the rights of other users from `state.db`, `state.db-wal` and `state.db-shm`, if it may. It does not change those of the group, so to give a group access, set its rights and those of the directory yourself. On a Mac, the group is usually `staff`, which has all users of the machine, so stop arvm and run `chmod 600` on an existing database that is not in the default directory in your home. While arvm runs, `state.db-wal` and `state.db-shm` keep the rights of the group.
- The database file does not shrink when data is deleted, but SQLite reuses the space. To shrink it, stop arvm and run `sqlite3 /var/lib/arvm/state.db VACUUM`, with the path of your database.

## Backup

The database has the API tokens, the history of jobs and the runners. Do not copy `state.db` while arvm runs, since recent changes are in other files. Use [`arvm database backup`](command-reference.md#back-up-and-restore-the-database), which works while the server runs. For the [service](systemd.md):

```bash
sudo install -d -o arvm -g arvm -m 700 /var/backups/arvm
sudo -u arvm arvm database backup --config /etc/arvm/config.yaml /var/backups/arvm/state.db
```

Keep the backup private. It has the hashes of the tokens and the logs of runners.

If the server runs as root, as [Firecracker needs it](firecracker.md#running-under-systemd), run the commands as root too, without `-u arvm`. They only work if no other user can change the directories of the database and of the backup, so give both to root first. Before that, look for links:

```bash
sudo find /var/lib/arvm /var/backups/arvm -type l
```

`chown -R` does not change what a link leads to, so give that to root too if arvm uses it. Then change the owner:

```bash
sudo chown -R root:root /var/lib/arvm /var/backups/arvm
```

arvm checks the owner and the mode of files and directories, but not the access lists of macOS, which can let other users change them too. `ls -le` shows them.

The backup only has the database. Also save these files, if you use them:

- The configuration file
- The private key of the GitHub app, from `github.private_key_path`
- The Gitea access token, from `gitea.token_path`
- If one of them is [encrypted by systemd](systemd.md#encrypt-the-private-key), the original instead of the `.cred` file, which only works on this server
- The cloud-init files in `instance.user_data`, and the scripts in `instance.setup_script`, `instance.job_started_hook` and `instance.job_completed_hook`
- `id_ed25519` in the [`data_dir` of the Firecracker backend](firecracker.md#configuration)

### Back up with a timer

To make a backup every night, create `/etc/systemd/system/arvm-backup.service`:

```ini
[Unit]
Description=Back up the arvm database

[Service]
Type=oneshot
User=arvm
ExecStart=/bin/sh -c 'exec /usr/local/bin/arvm database backup --config /etc/arvm/config.yaml "/var/backups/arvm/state-$$(date +%%Y%%m%%dT%%H%%M%%S).db"'
```

`User` must be the user that runs the server.

And `/etc/systemd/system/arvm-backup.timer`:

```ini
[Unit]
Description=Back up the arvm database every night

[Timer]
OnCalendar=daily
Persistent=true

[Install]
WantedBy=timers.target
```

Then start the timer, and make one backup to check it:

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now arvm-backup.timer
sudo systemctl start arvm-backup.service
```

If a backup fails, the service fails too, and its log says why. Nobody is told about it, so look at both from time to time, or add an `OnFailure=` unit to the service that tells you:

```bash
systemctl status arvm-backup.service
sudo journalctl -u arvm-backup.service
```

For example, a backup fails if someone added [an index or a table](command-reference.md#back-up-and-restore-the-database) to the database that arvm does not know.

arvm does not delete old backups. Copy them to another machine too, so that they survive the loss of this one.

### Restore

Only restore backups that you made yourself, and that nobody else could change. If you can, wait until all runners are gone before you stop the server, since arvm does not know what happened to them after the backup. To restore a backup:

```bash
sudo systemctl stop arvm
sudo -u arvm arvm database restore --config /etc/arvm/config.yaml /var/backups/arvm/state.db
sudo -u arvm arvm token list --config /etc/arvm/config.yaml
```

Check the list of tokens before you start the server, since tokens that were revoked after the backup work again. To revoke one again while the server is stopped, use its ID:

```bash
sudo -u arvm sqlite3 /var/lib/arvm/state.db "UPDATE api_tokens SET revoked = 1 WHERE id = '<token-id>'; SELECT changes();"
```

It prints the number of tokens that it changed, which must be `1`. With `0`, no token has this ID, and nothing was revoked.

Then start the server:

```bash
sudo systemctl start arvm
```

Afterwards, the server has the state of the backup:

- **Tokens** are those of the backup. A token that was revoked since then works again, and newer tokens do not.
- **Runners that are newer than the backup** are unknown to arvm. Their instances stay, and idle ones can still take a job. The command lists them with their backend. [`arvm instance prune`](command-reference.md#leftover-instances) then lists their instances and deletes those that are certainly from this server. Delete the others by name or on the backend yourself. A backup from a version of arvm without `arvm instance prune` has no [ID](multiple-hosts.md#servers-that-share-a-host), so after restoring it, the command does not know any instance as its own. Make a new backup after the update. They disappear from GitHub by themselves. In Gitea, one that never had a job stays listed until you delete it there.
- **Runners that were not set up yet in the backup** are deleted when arvm starts, even if they have a job by now. The command lists them too. If the backup does not have their instance, they are in the list of unknown runners instead.
- **Runners of the backup that are gone** are deleted from the database after the start.
- **Jobs** since the backup are missing in the history.
- **A pause and disabled pools** are those of the backup. With a backup from during a [pause](command-reference.md#pause), arvm starts paused and removes runners without a job until you run `arvmctl resume`. A pool that was disabled after the backup takes jobs again. The command shows whether the backup is paused, and which pools `arvmctl` had disabled or enabled. Disable others again with `arvmctl pool disable` as soon as the server runs. For a pool that the backup does not list as enabled, you can instead set `enabled: false` before you start the server. For one that it lists, that setting has no effect, since the saved state [wins](command-reference.md#pools): the pool takes jobs, and arvm logs a warning at startup.
- **The GitHub server** is that of the backup. If `github.api_url` has changed since then and the backup has runners, arvm does not start, see [Changing the server](#changing-the-server).

If the restore is killed or the power fails, the database is either the old or the restored one, and you can run the command again. There is one exception: if the old database was damaged or missing, `state.db` may be missing. arvm then does not start until you restore a backup, as long as it finds the files of the restore next to it. `arvm token create` does not create a new database then either.

The files of a damaged database belong together: `state.db.before-restore-<time>` and those with the same name and `-wal`, `-shm` or `-journal` at the end. If a restore was killed while it renamed them, the next one gives the rest a name with another time, so look at both.

A killed command can leave files such as `state.db.restore-1234` and `state.db.check-1234`, or files with `.tmp-1234` in their name. There can also be files with the same name and `-wal`, `-shm` or `-journal` at the end. All of them can have content of the database, and you can delete them once `state.db` is there again. A killed backup also leaves an empty file with the name of the backup, which `restore` refuses.

## See also

- [Getting started](getting-started.md) - a minimal configuration that runs a job
- [Backends](backends.md) - choosing a backend, with images, limits and tools
- [HTTP API](http-api.md#authentication) - what the authentication modes protect
