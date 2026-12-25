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

## Scale sets

A runner scale set is GitHub's name for a group of runners that grows and shrinks with demand. arvm uses them through GitHub's [scale set client](https://github.com/actions/scaleset), as Actions Runner Controller does.

The alternative is for GitHub to send a webhook for each job, but that needs a server that GitHub can reach. With scale sets, arvm opens the connection itself, so it works behind a firewall or NAT.

- arvm creates one scale set for each distinct set of pool labels, in the default runner group. Pools with the same labels share one.
- Its name is the [`scale_set_prefix`](configuration.md#github) followed by a hash of the labels, such as `arvm-1f2e3d4c5b6a`. New labels therefore lead to a new scale set.
- Scale sets stay on GitHub when arvm stops, so that jobs queue until it returns.
- arvm does not delete scale sets that no pool uses anymore. GitHub may still assign jobs to them, which then never run. arvm logs a warning with their names at startup, so that you can delete them.

## From job to runner

1. GitHub tells arvm how many jobs are assigned to a scale set.
2. The dispatcher compares that number, plus the pools' `min_runners`, with the runners that exist. It creates the missing ones in the pool with the most free capacity, within `max_runners` and `max_concurrent_runners`.
3. The runner manager creates an instance, waits until it is ready, and installs the Actions runner. With [cloning](backends.md#cloning-runners-from-a-base), the instance is a clone of a base that already has the runner.
4. arvm registers the runner with a just-in-time configuration, which is valid for a single runner.
5. GitHub gives the job to any idle runner in the scale set. This may not be the one created for it.
6. When the job completes, arvm deletes the instance.

arvm repeats the comparison every 10 seconds, so a failed runner is replaced even if no new job arrives.

If a job is canceled while its runner starts, the runner stays idle and takes the next job with the same labels.

### Bases

On backends with cloning, runners with the same image and setup share a base. Its name has a hash of everything that it contains, so a changed configuration never uses an old base.

- The first runner that finds no base starts a build. Runners that need the same base wait for that build, and fail if it does.
- A base is built under a temporary name and renamed once it is complete. An interrupted build is therefore never cloned.
- A base that is too old is still used while its successor is built in the background.
- A base is not deleted while it is being cloned.

## Runner states

| State | Meaning |
|-------|---------|
| `pending` | Waiting to be provisioned. |
| `provisioning` | The instance is being created, or the runner installed. Includes waiting for a [base](#bases). |
| `registering` | Registered on GitHub, and starting. |
| `idle` | Ready for a job. |
| `busy` | Running a job. |
| `terminating` | Being deleted. Still counts towards the limits. |
| `failed` | Could not be provisioned. Does not count towards the limits. |

`draining` and `completed` also exist in the code, but are not used.

## Runner logs

The [logs of a runner](http-api.md#runner-logs) must outlive its instance, but reading every instance all the time would be wasteful:

- arvm stores the output of the install scripts and provisioning errors in its database as they happen. If provisioning fails, it adds the console log.
- The Actions runner writes its output to `/var/log/arvm-runner.log` in the instance. arvm reads that file when someone asks for the logs, and every two seconds while someone follows them.
- Just before arvm deletes an instance, it saves the end of that file in the database. An instance that does not answer within 10 seconds is deleted without saving.

Jobs can change anything in their instance, including that file. arvm therefore limits how much it reads, and replaces characters that could control a terminal.

## Cleaning up

A missed message or a crash must not leave instances behind, so arvm does not rely on GitHub's messages alone. It saves every runner in its SQLite database, and checks them at startup and every minute:

- Runners whose setup was interrupted by a restart are deleted at startup.
- Unfinished [bases](#bases), those that no pool uses, and all but the newest of each kind are deleted at startup, before arvm creates runners. This only happens if a backend has cloning enabled. After a build, the older bases that it replaces are deleted too.
- Idle and busy runners that GitHub no longer knows are deleted. A runner unregisters after its job, so these are done.
- Runners that have been `failed` or `terminating` for more than five minutes are removed, along with their instance.

If a backend cannot delete an instance at that point, arvm logs an error and forgets the runner. Look for leftover instances whose names start with `arvm-`, or `arvm.build.` for bases.

arvm also deletes old runner logs, jobs and events from the database, at startup and every hour. The [retention settings](configuration.md#storage) say how long it keeps them.

## See also

- [Multiple hosts](multiple-hosts.md#how-jobs-are-shared) - how pools share jobs
- [Configuration](configuration.md) - the limits mentioned here
- [HTTP API](http-api.md) - reading the state of runners and jobs
- [Development](development.md) - building and testing arvm
