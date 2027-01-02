# Command reference

arvm ships two programs. `arvm` is the server that creates runners, and `arvmctl` talks to a running server over its [HTTP API](http-api.md).

## arvm

Run `arvm` on the machine that has access to your backends.

| Command | Description |
|---------|-------------|
| `arvm serve` | Start the server. It runs in the foreground until it receives `SIGINT` or `SIGTERM`. |
| `arvm doctor` | [Check the setup](#check-the-setup) and print how to fix what is wrong. |
| `arvm token create` | Create an API token directly in the server's database. Use it for the [first token](http-api.md#create-the-first-token), as the user that runs the server. Run as root, it gives the database files it creates to the owner of the directory that holds the database, which must already exist. |
| `arvm token list` | List the API tokens in the server's database as JSON, with the same [fields](http-api.md#token-fields) as the API. The server can be running. It never shows the tokens themselves. Run as root, it handles the files it creates like `token create`. |
| `arvm shell <runner>` | [Open a shell](#open-a-shell-in-a-runner) or run a command in the instance of a runner, given by its ID or name. |
| `arvm webhook test` | Send one test message to the [webhook for problems](notifications.md). The server can be running. |
| `arvm scale-set prune` | Delete the [scale sets](#unused-scale-sets) on GitHub that no pool uses, after a question. |
| `arvm instance prune [name...]` | Delete [leftover instances](#leftover-instances) on the backends, after a question. The server can be running. |
| `arvm database backup <file>` | Copy the server's database to a new file. The server can be running. See [Back up and restore the database](#back-up-and-restore-the-database). |
| `arvm database restore <file>` | Replace the server's database by a backup, after a question. Stop the server first. |
| `arvm version` | Print the version, commit, build date and Go version. |
| `arvm completion <shell>` | Print a completion script for `bash`, `zsh`, `fish` or `powershell`. `arvmctl completion` does the same for `arvmctl`. |

| Flag | Default | Description |
|------|---------|-------------|
| `--config`, `-c` | The file in `$XDG_CONFIG_HOME/arvm` or `~/.config/arvm`, then in `/etc/arvm` | Path to the configuration file, for `serve`, `doctor`, `token create`, `token list`, `shell`, `webhook test`, `scale-set prune`, `instance prune`, `database backup` and `database restore`. See [where arvm looks for it](configuration.md#where-arvm-looks-for-the-file). |
| `--name`, `-n` | None | Name of the token, for `token create`. |
| `--scope` | `read` | What the token [allows](http-api.md#scopes), for `token create`: `read`, `write` or `admin`. |
| `--expires-in` | None | How long the token is valid, for `token create`, as a duration such as `90m`, `12h`, `7d` or `1d12h`. The command prints the exact end. Without the flag, the token does not [expire](http-api.md#use-a-token). An empty value is an error. |
| `--print` | `false` | Print the command that opens the shell instead of running it, for `shell`. |
| `--yes`, `-y` | `false` | Delete or restore without a question, for `scale-set prune`, `database restore` and `instance prune`, which also needs names then. |
| `--version`, `-v` | | Same as `arvm version`. |
| `--help`, `-h` | | Show help for any command. |

```bash
arvm serve --config config.yaml
```

### Check the setup

`arvm doctor` checks the configuration, the data directory, the GitHub App, the Gitea server, the backends and the machine. Run it before the first start, or when jobs stay queued. The server can be running.

```bash
arvm doctor --config config.yaml
```

Example output:

```text
ok       configuration        config.yaml
ok       data directory       data
ok       database             /Users/me/arvm/data/state.db, which arvm creates
ok       disk                 212 GB free
ok       GitHub App           installed on me
problem  permissions          repository administration: read, needs write
         Fix: Set the repository permission "Administration" to "Read and write" in the settings of the app. me then has to accept the new permission in the settings of the installation
ok       repository           installed on me/app
ok       public repositories  me/app is not public
ok       runner version       2.339.1
ok       backend local        orbstack
ok       Orbstack version     2.3.1
warning  sleep                this Mac sleeps after 10 minutes
         Fix: Start arvm with "caffeinate -i arvm serve", which keeps the Mac awake while it runs
skipped  scale sets           needs the check "permissions" above

This output can have names, paths, IDs and addresses. Check it before you post it publicly.
1 problem, 1 warning
```

It changes nothing itself. The command line tool of a backend can create its own configuration when it runs for the first time, such as `~/.orbstack/run` for Orbstack.

Run it as the user that runs the server and with the same `PATH`, since the checks depend on what that user can read, write and run. For the service, see [how to run it as the `arvm` user](systemd.md#install-the-service), and how to run it if the private key is [encrypted](systemd.md#run-a-command-that-needs-the-key).

- With a relative `data_dir` or `database.path`, run it in the directory where the server starts. Otherwise it checks another database, and its command that creates a token names the wrong directory.
- A `problem` keeps arvm from starting or from getting jobs. A `warning` is a risk. A `skipped` check needs another one that failed, or something that could not be found out.
- The output can have the names of users, accounts, repositories, backends and scale sets, paths, the IDs of the app and its installation, and the addresses of servers. arvm hides the keys and tokens that it knows or recognizes, but check the output before you post it publicly.
- A backend that does not work is a `warning` that names its pools if another one works, since arvm then starts without it. It is a `problem` if none works, or if there are enabled pools but none of them has a backend that works. If doctor cannot read the database, it takes the enabled pools from the configuration, without changes by `arvmctl`.
- A network or profile that a pool uses but its backend does not have is a `warning` that names the pools. See [Networks and profiles](backends.md#networks-and-profiles).
- An Orbstack backend with [`min_free_disk_gb`](orbstack.md#free-disk-space) gets a line `disk of backend <name>`. It is a `warning` if less space is free, since arvm then creates no runners on it. It is not a `problem`, since arvm still starts.
- As root, it does not open a database that another user can change. The line then says which user to run it as.
- It does not look at access control lists. If you use them, check who can change the paths in a command before you run it with `sudo`.
- With a `gitea` section, it lists the runners of `gitea.scope` with the token. It cannot tell whether the token may also create runners.
- If arvm is [paused](#pause), a [pool](#pools) was disabled with `arvmctl`, or enabled although its setting is `false`, it shows a `warning`.
- On a Mac where [jobs may be able to reach the API](http-api.md#jobs-on-a-mac), a line `API access` names their backends. It is a `warning` if `api.auth.mode` lets them use the API without a token. There is also such a `warning` if [others on the network](http-api.md#remote-access) may be able to use the API without a token.
- Each check takes at most 10 seconds, and is a `problem` after that. Backends get 30 seconds, like when arvm starts. They are checked at the same time, and one that takes longer counts as one that does not work.
- A port for the API that is in use is not reported, since that is normal while the server runs. Neither is a database that a running server has locked.

The exit code is 1 if there is at least one problem. Otherwise it is 0, also with warnings.

### Open a shell in a runner

`arvm shell` opens a shell as root in the instance of a runner, for example to find out why a job hangs, or why it failed if its pool [keeps the machine](configuration.md#keep-the-machine-of-a-failed-job). It looks up the runner in the database and starts the tool that its backend uses, such as `docker`, `incus`, `orb` or `ssh`.

```bash
arvm shell --config config.yaml <runner>                          # by ID or name, see arvmctl runner list
arvm shell --config config.yaml <runner> -- su - runner           # as the user of the jobs
arvm shell --config config.yaml <runner> -- cat /etc/os-release   # a command instead of a shell
arvm shell --config config.yaml <runner> --print                  # only print the command
```

For the [service](systemd.md), run it with `sudo arvm shell <runner>`. As root, a remote that is only set up for the user `arvm` does not work. Use `sudo -H -u arvm arvm shell <runner>` then. `sudo` also removes variables such as `DOCKER_HOST`, so set them after it, as in `sudo DOCKER_HOST=... arvm shell <runner>`.

- **Who can use it:** everyone who can read arvm's configuration, write to its database and use the backend. Such a user could also run the backend's tool directly, so there is no setting that turns the command off. It is not in the API, the [dashboard](dashboard.md) or `arvmctl`, and no [token](http-api.md#scopes) allows it.
- **Which runners:** those with an instance that are `provisioning`, `registering`, `idle`, `busy`, [`kept`](configuration.md#keep-the-machine-of-a-failed-job) or `failed`. The server can be running or stopped. If the instance is stopped, the backend's tool fails, for example since the container is not running. Only `orb` starts the machine again instead.
- **The runner's job:** if one is running, the command says so, since what you change affects it. The instance is deleted as usual when the job ends, also with an open shell, which then ends too. A kept machine is deleted at its `kept_until`, and a shell does not change that.
- **What a job can do:** jobs can be root in their instance, so they can see and change what you type in it. Don't enter passwords there or connect to other machines from it. For Firecracker, `arvm shell` does not use your own SSH configuration, keys or agent.
- **On Orbstack:** the shell starts in `/root` of the machine and not in your current directory. A machine with `isolated: "false"` can still read and change the files of your Mac. `orb` passes some of your variables on to the machine, such as `HTTPS_PROXY`. `arvm shell` leaves out all but those for the terminal and the language, but the command that `--print` shows does not.
- **With Docker:** if you close the terminal without leaving the shell, its programs keep running in the container until that is deleted. Without a terminal, a command that reads its input to the end can wait forever if that input is empty. Redirect the input inside the command then, as in `arvm shell <runner> -- sh -c 'cat </dev/null'`. With [Kata's older Go runtime](docker.md#katas-older-go-runtime), nothing else can run in the container while a command with an empty input runs. Deleting the runner can hang too.
- **What is recorded:** before the shell or command starts, arvm stores the event `shell_opened` in its database, with the runner, its job, your user name and, with `sudo`, who called it. That last name comes from `SUDO_USER`, which the caller can change. The [logs of the runner](http-api.md#runner-logs) get a line without any name. Neither has the command or what you type. If this cannot be stored, nothing starts. `--print` records nothing.
- **Exit code:** that of the shell or command. It is 1 if arvm could not start it. Without a terminal, for example in a script or a pipe, the command runs without one.

### Unused scale sets

A change to a pool's labels or to [`scale_set_prefix`](configuration.md#github) leaves the old [scale set](architecture.md#scale-sets) on GitHub, which may still assign jobs to it. `arvm scale-set prune` lists the scale sets that have the configured prefix and that no pool uses, with their labels, creation date, waiting jobs and registered runners. It then asks once whether to delete them. Only `y` or `yes` does.

```bash
arvm scale-set prune --config config.yaml
```

Run it as a user that can read the configuration and the private key, such as `sudo -u arvm arvm scale-set prune` for the [service](systemd.md), or [this command](systemd.md#run-a-command-that-needs-the-key) if the key is encrypted. The server can be running, but restart it first if you changed its configuration.

- It only looks for the prefix in the configuration. After a change to `scale_set_prefix`, run it with a copy of the configuration that has the old prefix and a single pool with a label that you never used, since the scale sets for the labels in the copy count as used. Do this only once no server has the old prefix.
- Scale sets of disabled pools are in use.
- A scale set with registered runners or running jobs is listed, but kept. So is one for which GitHub gives no numbers, or impossible ones.
- If jobs wait for a scale set, the question says how many. The number can be too high. You may have to run them again.
- Just before each deletion, arvm reads the scale set again and opens a session for a moment, which GitHub should refuse if a server is connected. The scale set is kept if that happens, if it has runners by now, or if more jobs wait for it than the question said.
- If the command says that a server is connected, but there is none, try again later. A session can stay open for a while if the connection to GitHub broke.
- None of this shows a server that is stopped at the moment. If another server has the same prefix, check that it does not need the listed scale sets.

Without a terminal, for example in a script, the command deletes nothing unless you add `--yes`. The exit code is 1 if GitHub could not be asked, if a deletion failed, or if there was something to delete but no terminal. Otherwise it is 0, also if you answer no or if scale sets are kept.

### Leftover instances

arvm can [forget an instance](architecture.md#when-arvm-forgets-an-instance), for example after a restored backup. The instance then runs on, but no runner in the database has it. `arvm instance prune` lists such instances on all backends of the configuration, and asks once whether to delete those that this server created. Only `y` or `yes` does. Jobs that still run on them fail.

```
$ arvm instance prune
BACKEND         NAME                       CREATED           CREATED BY
incus-vms       arvm-linux-x64-1a2b3c4d    2026-12-23 14:05  this server
incus-vms       arvm-linux-x64-5e6f7a8b    2026-12-26 09:30  another arvm server
incus-vms       web                        2026-12-24 11:12  copy of arvm-linux-x64-1a2b3c4d
orbstack-local  arvm-linux-arm64-9c0d1e2f  -                 unknown

Those created by "unknown" are only deleted by name: arvm instance prune <name>
arvm does not delete those of another server, copies, or those with an unknown mark. Use the tool of their backend.

Delete 1 instance that this server created? A job that still runs on it fails. [y/N]
```

The times are in UTC. arvm marks each instance with the ID of its server and with its name, except with Orbstack, which has no place for that. The column `CREATED BY` says what the mark tells:

| Created by | Meaning | Deleted |
|------------|---------|---------|
| `this server` | It has the mark of this server and the name of a runner. | After the question, or by name |
| `another arvm server` | It has the mark of another server, or of this one with [another ID](multiple-hosts.md#servers-that-share-a-host). | Never |
| `copy of <name>` | Someone copied an instance of arvm. | Never |
| `unknown` | It has the name of a runner, but no mark. It is on Orbstack, or from a version of arvm without marks. | Only by name |
| `unknown mark` | arvm does not make such marks, for example with a name that no instance of arvm can have. | Never |

With names, the command deletes exactly these, also after a question. If one of them cannot be deleted, it says why and deletes nothing:

```bash
arvm instance prune arvm-linux-arm64-9c0d1e2f
```

Check first that no other arvm server uses an instance whose creator is unknown. For those that arvm never deletes, use the tool of their backend: `docker rm -f -v <name>`, `incus delete --force <name>` or `lxc delete --force <name>`.

- Run it as the user that runs the server, such as `sudo -u arvm arvm instance prune` for the [service](systemd.md), or as root with [Firecracker](firecracker.md#running-under-systemd). It needs neither the private key nor GitHub or Gitea.
- Machines of failed jobs that a pool [keeps](configuration.md#keep-the-machine-of-a-failed-job) still have a runner, so they are not listed. Neither are [bases](architecture.md#bases).
- Just before each deletion, arvm looks at the instance and the database again. It keeps the instance if a runner has it by now, or if the instance or the database has changed.
- If a backend does not answer within 30 seconds, the command says so and goes on with the others.

Without a terminal, for example in a script, the command deletes nothing unless you add `--yes` and the names. The exit code is 1 if a backend could not be searched completely, if a deletion failed, if a name cannot be deleted, or if there was something to delete but no terminal. Otherwise it is 0, also if you answer no or if instances are kept.

### Back up and restore the database

[Backup](configuration.md#backup) says what else to save, and how to make backups with a timer.

```bash
arvm database backup --config config.yaml backup.db
```

The backup is complete and checked once the command succeeds. It prints the path, the size, and the number of runners, jobs and tokens. An existing file is never overwritten, not even an empty one. Only the user that ran the command can read the file.

The command makes the same checks as `restore`, so that you can restore what it wrote. It fails with exit code 1 and writes no file if the database has something that this version of arvm does not know, such as an index that was added by hand, or a token whose ID is not a UUID. The error names it, and has the SQL statement that removes it, unless a name has other characters than letters, digits and underscores. Stop the server, open the database or a copy of it with `sqlite3`, and enter the statement at its prompt, not in a shell. `DROP TABLE` also deletes what is in the table. If the database is from a newer version of arvm, use that version instead.

```bash
arvm database restore --config config.yaml backup.db
```

Before the question, the command checks the backup. It shows the newest time in it and how many revoked tokens work again, whether arvm will be [paused](#pause) and which pools a command disabled or enabled, and lists the runners that arvm will not know or will delete. [Restore](configuration.md#restore) says what to do about them. Only `y` or `yes` restores it. Without a terminal, for example in a script, nothing changes unless you add `--yes`. The exit code is 0 if you answer no, and 1 after an error.

- The current database is kept as a file next to it, such as `state.db.before-restore-20261225T100000Z`, which you can restore too. If it has something that must be removed first, the command says so. arvm never deletes it. If the current database is damaged, its files are renamed instead. Until then, nothing changes in the database, its `-wal` and its `-journal` file. SQLite can change or create the `-shm` file, or create an empty `-wal` file. That is also so if `state.db` is empty, but has a `-wal`, `-shm` or `-journal` file next to it.
- If the database can be read, but its `-wal` or `-journal` file is damaged, SQLite drops that file, as at the next start of arvm. The kept database then lacks the changes that were only in it.
- If the command fails or you press Ctrl-C, the current database stays in place with all of its changes, unless the error says that the database was restored. That happens if only a later step failed, such as writing the messages to a full disk. If a damaged database was already renamed and cannot get its name back, the error says where its files are now. They belong together, so rename all of them back before you start the server, also those that end in `-wal`, `-shm` or `-journal`. If another process created a new database meanwhile, the error says so. Check which one you need before you rename anything.
- A backup from an older version of arvm is updated at the next start. One from a newer version is refused.
- The command fails if a server or another process uses the database, or if the file system does not support locks.

Run both commands as the user that runs the server. Root must not run them on the directory of another user, so they refuse to, and name the file or directory. If its owner also has the database, they say how to run the command as that user. They also refuse if other users can write to the database, its directory or one above it, including directories such as `/tmp`, and to the directory of a new backup. If the server itself [runs as root](configuration.md#backup), the directory must belong to root.

## arvmctl

`arvmctl` works from any machine that can reach the server. These flags apply to every command:

| Flag | Default | Description |
|------|---------|-------------|
| `--server`, `-s` | `ARVM_SERVER`, or `http://localhost:8443` | Address of the server. Use `https://` if [TLS](configuration.md#api) is enabled. |
| `--token`, `-t` | `ARVM_TOKEN`, or none | [Token](http-api.md#authentication) to send to the server. Needed when `api.auth.mode` is `required`, which is the default [on a Mac with most backends](http-api.md#jobs-on-a-mac), and to manage tokens. In `optional` mode, also needed over plain HTTP at a name that is [not in `api.allowed_hosts`](http-api.md#requests-without-a-token), other than `localhost`. |
| `--version`, `-v` | | Print the version. `arvmctl version` does the same. |
| `--help`, `-h` | | Show help for any command. |

When `--server` or `--token` is not given, arvmctl reads the `ARVM_SERVER` or `ARVM_TOKEN` environment variable instead. A flag always wins, even when it is empty, so `--token=""` sends no token. An empty variable counts as unset. Prefer `ARVM_TOKEN` over `--token`, since a token given as a flag ends up in your shell history and in the process list where other users can see it:

```bash
export ARVM_SERVER=https://arvm.example.com:8443
export ARVM_TOKEN=arvm_<64 hexadecimal digits>
arvmctl pool list
```

Commands that read data print JSON. Characters that could control a terminal or change the direction of text, for example in the name of a job, are written as `\u` and four hexadecimal digits, such as `\u202e`. Programs that parse the JSON get the original text. `arvm token list` does the same. In the output of `arvmctl runner logs`, such characters are replaced by `?`.

If the server refuses a request, the error has the status and the server's reason, such as `unexpected status: 404 Not Found: Runner not found`.

### Pause

Pause arvm before you update it or its host, so that running jobs finish and no new ones start:

```bash
arvmctl pause --wait && sudo systemctl stop arvm
# update and restart the host
arvmctl resume
```

Keep the first two commands on one line with `&&`. `--wait` fails if you press Ctrl-C or arvm cannot be asked, for example, and runners may still have jobs then. On two lines, arvm would be stopped anyway.

| Command | Description |
|---------|-------------|
| `arvmctl pause` | Create no runners in any pool, and remove those that have no job. |
| `arvmctl resume` | End the pause. New runners follow within 10 seconds. Pools that are [disabled](#pools) stay so. |

| Flag | Command | Description |
|------|---------|-------------|
| `--wait`, `-w` | `pause` | Wait until no runner is left. |

A pause is saved, so it still applies after a restart until you run `arvmctl resume`. arvm logs a warning when the pause starts, at each start and once a day, and `arvm doctor` shows the pause. `pause` returns at once, and the runners are removed in the background:

- Runners that are still being set up are deleted.
- After many quick changes, for example `pause` and `resume` several times, it can take 5 seconds until arvm removes the next runners.
- Idle runners are removed from GitHub or Gitea first, and their instance is deleted only after that. A runner that just got a job is kept until the job is done. If GitHub or Gitea does not answer, arvm keeps the runner and tries again every minute.
- Busy runners finish their job.

Jobs wait during a pause:

- **GitHub:** arvm stays connected. For about a minute, until GitHub knows of the pause, it can still assign jobs to arvm. These wait until arvm resumes, and no other runner gets them. GitHub cancels jobs that are queued for more than 24 hours.
- **Gitea:** arvm takes no jobs. They stay in Gitea's queue, so other runners of Gitea that have their labels can take them.

With `--wait`, the command prints how many runners are left whenever that changes, and exits once there are none. It does not wait for [kept machines](configuration.md#keep-the-machine-of-a-failed-job) of failed jobs, or for `failed` runners whose instance is deleted, and says how many of them are kept. At the end, it also prints how many jobs wait.

- There is no time limit. Ctrl-C ends the waiting with exit code 1, but not the pause.
- If nothing changes for a minute, it prints the names and states of the runners that are not `busy`, since removing them may not work. An `idle` or `registering` runner stays until GitHub or Gitea confirms that it has no job, so look at the log of arvm for the reason. If the [backend of a runner is unavailable](multiple-hosts.md#hosts-that-are-down), its instance cannot be deleted until the backend works again, and the command says so.
- If a request fails, for example while arvm restarts, it tries again for a minute and then exits with an error. If arvm refuses the request, for example since the token is no longer valid, it exits at once. Neither ends the pause, so you can run the command again.
- If arvm resumes meanwhile, it exits with an error.

### Runners

Use these to see what arvm has created and to remove a runner that is stuck.

| Command | Description |
|---------|-------------|
| `arvmctl runner list` | List runners. |
| `arvmctl runner logs <runner-id>` | Print a runner's [logs](http-api.md#runner-logs): the output of its setup and of the Actions runner, but not of the job's steps. Also works after the runner is deleted, until the [retention](configuration.md#storage) ends. |
| `arvmctl runner delete <runner-id>` | Delete a runner and its instance, even if it is running a job. If that takes longer than 20 seconds, it goes on in the background. |

| Flag | Command | Description |
|------|---------|-------------|
| `--pool`, `-p` | `runner list` | Only list runners of this pool. |
| `--state` | `runner list` | Only list runners in this [state](architecture.md#runner-states). |
| `--follow`, `-f` | `runner logs` | Keep printing new lines until the runner is deleted. Stop with Ctrl-C. |

```bash
arvmctl runner list --pool linux-runners --state idle
```

The output has the same [fields](http-api.md#runner-fields) as the API, including why a runner failed.

### Pools

Disable a pool before maintenance on its host. No new runners are created in it, and those without a job are removed as in a [pause](#pause). Busy runners finish their job.

`enable` and `disable` are saved, so they still apply after a restart. They win over the pool's [`enabled` setting](configuration.md#pools), but only until you change that setting. arvm logs a warning at startup for each disabled pool, and for each pool that was enabled with `arvmctl` although its setting is `false`.

arvm stays connected to GitHub, and keeps asking [Gitea](gitea.md), for a disabled pool, so you can enable it without a restart. Jobs that only match disabled pools wait until one is enabled.

| Command | Description |
|---------|-------------|
| `arvmctl pool list` | List pools with their backend, labels and limit. |
| `arvmctl pool status <pool-name>` | Count a pool's idle, busy and pending runners. |
| `arvmctl pool enable <pool-name>` | Allow new runners in a pool. |
| `arvmctl pool disable <pool-name>` | Stop creating runners in a pool, and remove those that have no job, also a [kept machine](configuration.md#keep-the-machine-of-a-failed-job). |

```bash
arvmctl pool disable linux-runners
```

`enable` and `disable` fail if the pool does not exist.

### Jobs

| Command | Description |
|---------|-------------|
| `arvmctl job list` | List jobs that ran on arvm, newest first. |

| Flag | Default | Description |
|------|---------|-------------|
| `--since` | `24h` | How far back to look, as a Go duration such as `90m` or `24h`, or in days of 24 hours such as `7d`. Units can be combined, such as `1d12h`. |
| `--pool`, `-p` | None | Only list jobs of this pool. |

```bash
arvmctl job list --since 7d
```

The output has the same [fields](http-api.md#job-fields) as the API.

### Usage

| Command | Description |
|---------|-------------|
| `arvmctl usage` | Show how many minutes the jobs of each repository used, with the most first, and what they would have [cost elsewhere](configuration.md#estimated-costs). |

| Flag | Default | Description |
|------|---------|-------------|
| `--since` | `30d` | How far back to look, as for [`arvmctl job list`](#jobs). |
| `--pool`, `-p` | None | Only count jobs of this pool. |

```bash
arvmctl usage --since 7d --pool linux-runners
```

The output has the same [fields](http-api.md#usage-fields) as the API. `covered_since` says since when arvm has all jobs.

### Configuration files

These commands do not contact the server, and need no token.

| Command | Description |
|---------|-------------|
| `arvmctl config validate <config-file>` | Check a file. It finds unknown, missing and contradictory settings and wrong values, but does not test credentials or backends. |
| `arvmctl config schema` | Print the JSON Schema that this version checks files with, for [editors](configuration.md#editor-support). |

```bash
arvmctl config validate config.yaml
```

### Tokens

Use these to give each person or program its own token, so that you can revoke one without affecting the others. They need an admin token in `ARVM_TOKEN` or `--token`, in every authentication mode. Create the first one with [`arvm token create`](#arvm).

| Command | Description |
|---------|-------------|
| `arvmctl token list` | List every token, oldest first, including revoked and expired ones. It never shows the tokens themselves. |
| `arvmctl token create` | Create a token, and print it with its ID. It is not shown again. |
| `arvmctl token revoke <token-id>` | Make a token unusable right away. |

| Flag | Command | Default | Description |
|------|---------|---------|-------------|
| `--name`, `-n` | `token create` | None | Name that says what the token is for. |
| `--scope` | `token create` | `read` | What the token [allows](http-api.md#scopes): `read`, `write` or `admin`. |
| `--expires-in` | `token create` | None | How long the token is valid, as a duration such as `90m`, `12h`, `7d` or `1d12h`. The command prints the exact end. Without the flag, the token does not [expire](http-api.md#use-a-token). An empty value is an error. |

```bash
arvmctl token create --name monitoring --scope read
arvmctl token create --name release-test --scope read --expires-in 7d
```

If `token create` fails after it reached the server, for example because the connection broke, a token may exist that you never saw. The error then says so: look for the token with `arvmctl token list`, and revoke it. Without a standard output that someone can see, such as with `> /dev/null`, neither `arvmctl` nor `arvm` creates a token. If the new token cannot be printed, for example because the program that reads it from a pipe has ended, the error names its ID, so that you can revoke it.

`token list` prints the same [fields](http-api.md#token-fields) as the API. Use it to find the ID that `token revoke` needs.

## See also

- [Configuration](configuration.md) - the file that `arvm serve` reads
- [HTTP API](http-api.md) - the endpoints behind `arvmctl`
- [Architecture](architecture.md#runner-states) - what each runner state means
