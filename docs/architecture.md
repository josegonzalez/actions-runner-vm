# Architecture

This page explains how arvm turns a queued job into a running one. Read it when a job does not start where you expect, or before changing the code.

## Overview

```text
+--------------------------------------------------+
|                  GitHub Actions                  |
+------------------------+-------------------------+
                         | Long-poll HTTPS
+------------------------+-------------------------+
|                     Listener                     |
|        One scale set per set of pool labels      |
+------------------------+-------------------------+
                         |
+------------------------+-------------------------+
|                    Dispatcher                    |
|     Compares jobs with runners, picks a pool     |
+------------------------+-------------------------+
                         |
+------------------------+-------------------------+
|                  Runner manager                  |
|        Provisions, tracks, deletes runners       |
+------------------------+-------------------------+
                         |
+------------------------+-------------------------+
|                     Backends                     |
|  Orbstack, Incus, LXD, Docker, Firecracker       |
+--------------------------------------------------+
```

The diagram shows the way of a GitHub job. For Gitea, its own listener takes the place of the first two boxes, see [Gitea](#gitea). The rest is the same.

## Scale sets

A runner scale set is GitHub's name for a group of runners that grows and shrinks with demand. arvm uses them through GitHub's [scale set client](https://github.com/actions/scaleset), as Actions Runner Controller does.

The alternative is for GitHub to send a webhook for each job, but that needs a server that GitHub can reach. With scale sets, arvm opens the connection itself, so it works behind a firewall or NAT.

- arvm creates one scale set for each distinct set of pool labels, in the default runner group. Pools with the same labels share one.
- Its name is the [`scale_set_prefix`](configuration.md#github) followed by a hash of the labels, such as `arvm-1f2e3d4c5b6a`. New labels therefore lead to a new scale set.
- arvm turns off the [runner's own updates](configuration.md#old-runner-versions) in its scale sets. If that fails for an existing one, you can [create it again](#creating-a-scale-set-again).
- Scale sets stay on GitHub when arvm stops, so that jobs queue until it returns.
- arvm does not delete scale sets that no pool uses anymore by itself, since another server may use them. GitHub may still assign jobs to them, which then never run. arvm logs a warning with their names at startup. Delete them with [`arvm scale-set prune`](command-reference.md#unused-scale-sets). Before you change the labels of a pool, let its queued jobs finish.

### Creating a scale set again

arvm tries to turn off the runner's updates once for each existing scale set, and again after a restart. If GitHub refuses or ignores the change, arvm logs `Failed to turn off the updates of the Actions runner`. Everything else works as before, but runners may still update themselves before a job.

New scale sets always have the setting. If the warning also appears after a restart, you can let arvm create the scale set again:

1. Disable every pool with its labels with [`arvmctl pool disable`](command-reference.md#pools), so that arvm creates no more runners and removes those without a job.
2. Wait until the other runners of these pools have finished their job.
3. When `arvmctl runner list` shows no runners of these pools, stop arvm.
4. Check on GitHub that no job waits for the scale set, since new ones can arrive at any time. Then delete the scale set. The log has its name as `scale_set`.
5. Start arvm. It creates the scale set.
6. Enable the pools again with `arvmctl pool enable`.

## From job to runner

1. GitHub tells arvm how many jobs are assigned to a scale set.
2. The dispatcher compares that number, plus the pools' `min_runners`, with the runners that exist. It creates the missing ones in the pool with the most free capacity, within `max_runners` and `max_concurrent_runners`.
3. The runner manager creates an instance, waits until it is ready, and installs the Actions runner for the [user that runs jobs](backends.md#the-user-that-runs-jobs). Then it runs the pool's [setup script](backends.md#preparing-images-and-tools), if there is one. With [cloning](backends.md#cloning-runners-from-a-base), the instance is a clone of a base in which all of that was done once.
4. arvm registers the runner with a just-in-time configuration, which is valid for a single runner.
5. arvm starts the runner and waits until GitHub says that it is [connected](#runners-that-do-not-connect).
6. GitHub gives the job to any connected runner in the scale set. This may not be the one created for it.
7. When the job completes, arvm deletes the instance.

Creating an instance until it is ready may take 30 minutes, and installing, registering and starting the runner another 30 minutes. A [setup script](backends.md#preparing-images-and-tools) may take 30 minutes on top of that. A runner that takes longer fails, so that a step that hangs does not keep its job waiting forever. The time in which a runner waits for its turn or for a [base](#bases) does not count. With cloning, building a base may take 30 minutes, or 60 with a setup script, and cloning an instance and waiting until it is ready 5 minutes each.

arvm repeats the comparison every 10 seconds, so a failed runner is replaced even if no new job arrives. By default, it also does so [as soon as a runner is deleted](configuration.md#replacing-runners).

During a [pause](command-reference.md#pause), arvm stays connected to GitHub, but tells it that there is no room for jobs. GitHub learns that with arvm's next request, which can take about a minute. arvm still accepts jobs that GitHub offers until then, and they wait until arvm resumes. Gitea does not assign jobs to arvm. It keeps them in its queue, where arvm only counts them during a pause.

If a job is canceled while its runner starts, the runner stays idle and takes the next job with the same labels.

### Runner files

If the backend is on arvm's host, arvm [downloads the runner once](backends.md#downloads-of-the-runner) and sends it to each instance.

- The first runner that needs a file starts the download. Others that need the same file wait for it. It goes on if the first runner is deleted or reaches its own time limit, and may take 45 minutes. A download that stands still ends after one minute.
- A file is downloaded under a temporary name and renamed once its checksum is right. An interrupted download is therefore never used.
- An instance that already has the wanted version gets nothing.
- An instance that receives a damaged file, or cannot store it, downloads the runner itself. After a damaged file, arvm checks its own one at once, and keeps using it if that is right.

### Action files

arvm keeps the actions of [`global.cached_actions`](configuration.md#actions-on-the-host) on its host, and sends them to each instance of a GitHub pool whose backend is on that host.

- Only arvm writes these files. Nothing is copied back from an instance, so a job cannot change what the next one runs. A job with root can only change its own copy.
- GitHub has no checksums for the archives, so arvm trusts what GitHub sends over HTTPS for the commit. The checksums that arvm remembers of its downloads only notice changes on the host afterwards. A file that changed is not sent, and downloaded again after some minutes. After a restart, arvm downloads all files again.
- The files are copied before the runner is registered, and into each clone instead of its base. A new version of an action therefore needs no new base.
- They get their final name in the instance once all have arrived. If copying fails or takes longer than a minute, the runner starts without them, and the script deletes what arrived, unless it is killed.

### Bases

On backends with cloning, runners with the same image and setup share a base. Its name has a hash of everything that it contains, so a changed configuration never uses an old base.

- The first runner that finds no base starts a build. Runners that need the same base wait for that build, and fail if it does.
- A base is built under a temporary name and renamed once it is complete. An interrupted build is therefore never cloned.
- A base that is too old is still used while its successor is built in the background.
- A base is not deleted while it is being cloned.

## Gitea

A [Gitea](gitea.md) server does not send its jobs, and has no scale sets. After each [`gitea.poll_interval`](configuration.md#gitea), arvm lists the queued and the running jobs of its scope:

1. A queued job counts for one set of Gitea pools with the same labels: of those that have all of the job's labels, the one with the fewest labels that has an enabled pool whose backend works.
2. The dispatcher creates missing runners as for GitHub. A free place under [`max_concurrent_runners`](configuration.md#global) goes to the set with the oldest waiting job.
3. Once an instance is ready and gitea-runner installed, arvm registers an ephemeral runner with Gitea, and passes only that runner's credentials to the instance. Gitea's registration token is shared and can be used again, so a job must never read it.
4. Gitea gives the job to a runner with its labels. This may not be the one created for it.
5. When a job is in neither list anymore, arvm asks for it, and deletes the instance once Gitea says that it is completed.

If the lists cannot be read, arvm keeps the last demand, and completes no job.

## Runner states

| State | Meaning |
|-------|---------|
| `pending` | Waiting to be provisioned. |
| `provisioning` | The instance is being created, or the runner installed. Includes waiting for a [base](#bases). |
| `registering` | Registered at its provider, and starting. For GitHub, lasts until the runner is [connected](#runners-that-do-not-connect), or gets a job. For Gitea, until it was started. |
| `idle` | Ready for a job. |
| `busy` | Running a job. |
| `kept` | Its job failed, and the pool [keeps the machine](configuration.md#keep-the-machine-of-a-failed-job) for a while. Counts towards the limits, but gets no job. |
| `terminating` | Being deleted. Counts towards the limits until its instance is gone. |
| `failed` | Could not be provisioned. Counts towards the limits until its instance is deleted, which usually happens at once. |

`draining` and `completed` also exist in the code, but are not used.

## Runner logs

The [logs of a runner](http-api.md#runner-logs) must outlive its instance, but reading every instance all the time would be wasteful:

- arvm stores the output of the install scripts, the setup script and provisioning errors in its database as they happen. If provisioning fails, it adds the console log.
- The Actions runner, or gitea-runner, writes its output to `/var/log/arvm-runner.log` in the instance. arvm reads that file when someone asks for the logs, and every two seconds while someone follows them.
- Just before arvm deletes an instance, or when it starts to [keep](configuration.md#keep-the-machine-of-a-failed-job) it, it saves the end of that file in the database. An instance that does not answer within 10 seconds is deleted without saving.
- At the same time, it reads how many processes the kernel killed for lack of memory. If the runner is [lost](http-api.md#lost-runners), it also saves the end of the runner's own logs, and asks Docker how the container stopped if that no longer runs.
- A script in the instance measures [what the job uses](backends.md#choose-limits) every five seconds, and writes the highest values to `/run/arvm/usage`. It runs as root, goes on while arvm restarts, and ends with the runner. arvm reads that file at the same time as the output, and stores the numbers with the job. With Orbstack, arvm also asks for the size of the machine, before the runner starts and at the end.

Jobs can change anything in their instance, including these files. arvm therefore limits how much it reads, and replaces characters that could control a terminal.

## Cleaning up

A missed message or a crash must not leave instances behind, so arvm does not rely on GitHub's messages or Gitea's job lists alone. It saves every runner in its SQLite database, and checks them at startup and every minute:

- Runners whose setup was interrupted by a restart are deleted at startup. If a runner was already registered, it may have a job, so arvm first asks its provider to remove it.
- Unfinished [bases](#bases), those that no pool uses, and all but the newest of each kind are deleted at startup, before arvm creates runners. This only happens if a backend has cloning enabled. After a build, the older bases that it replaces are deleted too.
- Idle and busy runners that their provider no longer knows are deleted. A runner unregisters after its job, so these are done. If the pool keeps the machines of failed jobs, arvm [waits for the result](configuration.md#keep-the-machine-of-a-failed-job) of a busy one first.
- Idle runners that are [not connected](#runners-that-do-not-connect), for example since their host was restarted, are replaced.
- The job of a busy runner is stopped if it runs longer than the pool's [`max_job_time`](configuration.md#job-time-limit). This also works while GitHub or Gitea cannot be reached, and during a pause.
- Machines of failed jobs that a pool [keeps](configuration.md#keep-the-machine-of-a-failed-job) are deleted when their time is over. This also works while GitHub or Gitea cannot be reached. After the job, arvm asks GitHub or Gitea once to remove the runner, and again every minute until there is an answer.
- Runners without a job are removed if their pool is [disabled](command-reference.md#pools) or arvm is [paused](command-reference.md#pause). This also happens right after the command. During a pause, it includes runners of pools that are no longer in the configuration. arvm removes a registered runner from its provider first, and keeps it if it [has a job](#runners-that-may-have-a-job).
- The instance of a `failed` runner is deleted at once, after its output and console log are saved. The runner stays listed for five minutes.
- If a backend cannot delete an instance, for example because its host is down, the runner stays `terminating` or `failed` and keeps counting towards the limits. arvm tries again every five minutes, also after a restart. If GitHub or Gitea cannot be reached to ask whether the runner [has a job](#runners-that-may-have-a-job), arvm asks again every minute.
- Idle runners of a pool that now has [another provider](gitea.md#move-a-pool-to-another-provider) are deleted, unless they have a job.
- If the instance is gone, but GitHub or Gitea cannot be reached to remove the runner there, the runner stays `terminating` and arvm tries again every five minutes, for up to a day. It no longer counts towards the limits.

Instances are deleted in the background, at most five at a time for each backend, so a host that does not answer does not delay the others. Each attempt may take 5 minutes, and counts as failed after that. An instance that is still being created is deleted as soon as it runs, or once its creation has ended.

If creating an instance is stopped at its time limit, the backend may still go on with it, for example with the download of an image. If the instance does not exist by then, arvm keeps looking for it for 30 minutes, or until arvm is restarted. Until then, its runner stays listed and counts towards the limits. If the instance only appears after a restart, [`arvm instance prune`](command-reference.md#leftover-instances) finds it. This does not apply to Firecracker, which creates its VMs without a server.

### Jobs that run too long

Pools can limit how long a job may run with [`max_job_time`](configuration.md#job-time-limit). arvm looks for longer jobs every minute, for the first time one minute after it has started, since jobs can end while arvm is stopped.

1. arvm sends `SIGTERM` to the runner's process in the instance, `Runner.Listener` or `gitea-runner`. The runner then cancels the job and reports its end, so that it is not shown as running until GitHub notices that the runner is gone.
2. When arvm hears of that, it deletes the runner as after any other job.
3. If it does not hear of it within two minutes, also because the runner could not be asked, arvm deletes the instance with the job. It is the only case in which arvm does so by itself.

If arvm restarts in between, it starts again with the first step. If the limit is higher or gone by then, and the runner has not ended the job, the job goes on. It logs a warning with the pool and the job, adds an entry to the [logs of the runner](http-api.md#runner-logs), and stores the event `job_time_limit` in its database, each only once, unless the limit has changed.

### Jobs without an end

GitHub tells arvm in a message that a job is over. If arvm misses it, for example since it was stopped, the runner of the job is deleted once GitHub no longer knows it. The job then gets the status `unknown`, without a result or an end, since arvm does not guess them. Look at the run on GitHub for the result. If the message still arrives later, the job becomes `completed` as usual. If the job starts again on another runner, it becomes `in_progress` again. For Gitea, the record of the new runner replaces the old one. If the ID of a Gitea job now stands for another job, for example since Gitea was installed again, the old one becomes `completed` without a result.

At startup, jobs that are `in_progress` but have no runner anymore also become `unknown`. The [retention](configuration.md#storage) applies to them as to other jobs, but counts from when the job started, and is at least 5 days.

### After a change of the GitHub server

Another GitHub server does not know the existing runners. arvm would take them for done, and delete them during their jobs. It therefore remembers the server that its runners belong to. If `github.api_url` names another one, arvm exits at startup, before it changes anything, until the runners are gone. Runners whose job is over, and `failed` ones whose instance is deleted, do not count. See [Changing the server](configuration.md#changing-the-server) for the steps.

### Runners that do not connect

A runner whose process does not run would otherwise count as one that takes the next job, and the job would wait for it. arvm therefore asks GitHub whether its runners are connected:

- After it has started a runner, arvm asks every 5 seconds, after 30 seconds every 15 seconds, and for the last time after 2 minutes. Most runners are connected at the first question. If GitHub still says that the runner is offline, its setup has failed with `the runner did not connect to GitHub within 2m0s`. During the wait, the runner no longer counts towards [`dispatch_concurrency`](configuration.md#global).
- Every minute, arvm asks about runners that have been idle for more than 2 minutes, at most 20 of them in turn. One that is offline in two checks in a row is replaced, and arvm logs a warning with its pool.

In both cases, arvm asks GitHub to remove the runner first, and keeps it if it [has a job](#runners-that-may-have-a-job). It also keeps a runner if GitHub does not answer, or does not clearly say that the runner is offline. Busy runners are not checked, since GitHub itself ends the job of a runner that is gone.

For Gitea, a runner counts as ready once it was started. Every minute, arvm asks about each runner that has been idle or busy for more than 2 minutes, and replaces an idle one that is offline in two checks in a row, unless it has a job. This does not count as a failed setup.

These questions count towards the hourly limit that GitHub has for the requests of an app. A new runner usually takes one, and one that does not connect takes 12. The checks take at most 1200 an hour.

### Runners that may have a job

Setting up a runner can fail after it was started, for example if the connection to its host breaks or if GitHub says that it is offline. The runner may have a job in spite of that. arvm therefore asks GitHub to remove a registered runner before it deletes the instance, which GitHub refuses while the runner has a job:

| GitHub's answer | What happens after a failed setup |
|-----------------|-----------------------------------|
| The runner was removed | The runner becomes `failed`, and its instance is deleted. |
| The runner has a job, or is unknown because its job is over | The runner is kept as if its setup had worked, and deleted after its job. |
| An error | The runner becomes `failed`, but its instance is kept until GitHub answers. |

An idle runner that is offline is only deleted after the first answer. After any other, it stays idle.

Gitea also removes a runner that has a job, and does not reliably say whether there is one. arvm therefore looks for the job before it removes a registered Gitea runner: it disables the runner, so that it gets no new job, waits 2 seconds, and reads the running jobs twice. It also asks for each job that it has stored for the runner and that is not completed. This can take up to 2 minutes. If Gitea cannot answer, or a list is incomplete, the runner stays disabled, its instance is kept and arvm asks again. Only if the lists stay unusable for a runner without a known job, and Gitea says for 24 hours that it is not busy, is it removed. See the [job time limit](gitea.md#job-time-limit).

The same question comes before each further attempt to delete an instance, also if you deleted the runner yourself, but not if its job is over or arvm [stopped it](#jobs-that-run-too-long). If the first attempt failed and the runner has a job, arvm only tries again after that job, so repeat the deletion if it cannot wait.

arvm logs a warning for each runner that it keeps because it has a job or GitHub cannot be asked, once a day, with the command that deletes it anyway:

```bash
arvmctl runner delete <runner-id>
```

### When arvm forgets an instance

arvm only forgets a runner whose instance it could not delete if the backend says that the instance does not exist, or if the backend is no longer in the configuration. Before you remove a backend, delete its runners. A database that was lost or restored from an older backup does not know newer instances either.

[`arvm instance prune`](command-reference.md#leftover-instances) finds these leftover instances on the backends in the configuration, and deletes them after a question. To know which ones are its own, arvm has a random ID in its database and marks each instance with this ID and the name of the instance: with the label `arvm.server` in Docker, the config key `user.arvm.server` in Incus and LXD, and in `meta.json` with Firecracker. Orbstack has no place for a mark. The ID is no secret, and jobs in Incus and LXD may be able to read it.

When arvm starts, it looks for leftover instances with its own mark, and logs a warning with their names if there are some, or with the backend if it cannot search one. It never deletes them by itself.

The command does not list bases. Look for unfinished ones yourself on the host of a backend that you removed. Their names start with `arvm.build.`.

arvm also deletes old runner logs, jobs and events from the database, at startup and every hour. The [retention settings](configuration.md#storage) say how long it keeps them.

## See also

- [Multiple hosts](multiple-hosts.md#how-jobs-are-shared) - how pools share jobs
- [Configuration](configuration.md) - the limits mentioned here
- [HTTP API](http-api.md) - reading the state of runners and jobs
- [Development](development.md) - building and testing arvm
