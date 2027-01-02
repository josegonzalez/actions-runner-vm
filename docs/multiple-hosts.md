# Multiple hosts

A single arvm server can create runners on several machines, such as a group of Raspberry Pis. Use this when one host cannot run enough jobs at once.

Running one arvm server per host also works, but each then needs its own [`scale_set_prefix`](configuration.md#github), and GitHub decides which one gets a job without knowing how busy the hosts are. A single server sees every host and sends each job to the one with the most room. Each server needs its own database: arvm does not start while another server on the same machine uses its [`database.path`](configuration.md#storage).

If you run one server per host in the same repository or organization:

- Give each its own `scale_set_prefix`. Two servers with the same prefix and labels compete for one scale set.
- Give each its own data directory. Never run two servers with the same one, since arvm deletes the other's unfinished runners when it starts.
- Give each its own private key of the GitHub App, so that you can revoke one alone.
- Use different labels if a job must run on a certain host. With the same labels, GitHub may give a job to a host that is full while another is free.
- A host that is off may keep jobs that GitHub has already assigned to it. They can wait even if another host is free.
- For [Gitea](gitea.md), there is no prefix to set. Servers with the same labels in the same scope all create a runner for each job, so use different labels, or one server.

On a Mac, arvm's API needs a token by default with the backends on this page, also for the `arvmctl` commands here. See [Jobs on a Mac](http-api.md#jobs-on-a-mac).

## Servers that share a host

Several arvm servers can use the same Docker, Incus or LXD server, each with its own database. Each has an ID, with which it marks its instances, so that [`arvm instance prune`](command-reference.md#leftover-instances) does not delete those of another server.

- **A new ID:** the ID belongs to the name of the host and the path of the database. If one of them changes, arvm gets a new ID at its next start, and leftover instances from before are listed as those of `another arvm server`.
- **Copies of a database:** two servers with the same host name, the same path and a copy of the same database have the same ID, for example in two containers. Each then takes the other's runners for its own leftover instances. Give them different host names, or delete the ID in the copy while its server is stopped: `sqlite3 state.db "DELETE FROM settings WHERE key = 'server_id'"`.
- **Copies of an instance:** if you copy the instance of a runner, give the copy another name. With the same name, for example in another project, arvm cannot tell it from the original and deletes it with its own leftover instances.
- **Orbstack:** arvm cannot mark its machines, so the creator of a leftover one is always `unknown`.

## Separate Incus servers

This suits hosts that should stay independent. If one fails, the others continue. arvm also [starts without it](#hosts-that-are-down).

Add each host as a remote on the machine that runs arvm:

```bash
incus remote add pi1 https://pi1:8443
incus remote add pi2 https://pi2:8443
```

Remotes belong to the user who adds them, so run these commands as the user arvm runs as. Then define one backend and one pool per host, with the same labels:

```yaml
backends:
  - name: pi1
    type: incus-container
    remote: pi1
  - name: pi2
    type: incus-container
    remote: pi2

pools:
  - name: pi1-runners
    backend: pi1
    labels: [self-hosted, linux, arm64]
    instance:
      image: images:ubuntu/22.04
    max_runners: 2
    ephemeral: true
  - name: pi2-runners
    backend: pi2
    labels: [self-hosted, linux, arm64]
    instance:
      image: images:ubuntu/22.04
    max_runners: 2
    ephemeral: true
```

## How jobs are shared

Pools share jobs when they have the same [provider](configuration.md#pools) and the same set of labels. Their order and case do not matter. A job can run in any of them, so all of them should isolate jobs equally well.

- A new runner goes to the pool with the most free capacity, which is `max_runners` minus its current runners.
- Once a pool is full, its jobs go to the others. When all are full, jobs wait on GitHub or Gitea.
- Each pool's `max_runners` is the limit for that host. Set it to what the host can handle.
- A pool whose runners fail to provision is skipped for 10 seconds. The delay doubles with each further failure, up to 5 minutes.
- Pools with different labels do not share jobs, even if a job matches both. GitHub then picks one of them. For Gitea, arvm [picks one](gitea.md#labels-and-jobs).

To take a host out for maintenance, disable its pool, which also removes its runners without a job, and wait for its busy runners to finish:

```bash
arvmctl pool disable pi1-runners
arvmctl pool status pi1-runners
```

A host must be trusted. The program of its backend, such as `incus` or `docker`, reads the answers of the host's server without a limit, so a hostile or broken server can use up the memory of the machine that runs arvm. If arvm runs [as a service](systemd.md), `MemoryMax=` in its unit limits the memory of the service and of the programs that it starts. That includes the VMs of the [Firecracker backend](firecracker.md), also those that keep running while arvm restarts, so leave room for all of them. It does not limit the backend's own server, such as `incusd` or `dockerd`, or commands that you run yourself, such as `arvm doctor`. If the service reaches the limit, systemd stops all of it, with the VMs of Firecracker and their jobs unless the unit has [`KillMode=process`](firecracker.md). With `OOMPolicy=continue` in the unit, only the process that the kernel killed ends, unless that is arvm itself. It can also be a VM.

## Hosts that are down

When arvm starts, it checks all backends at the same time, for up to 30 seconds each. If at least one works, it starts, and logs an error for each of the others. If none works, it exits with `failed to initialize backends` and the error of each.

A pool whose backend did not work gets no runners. New jobs go to other pools with the same labels, or wait on GitHub or Gitea. A Gitea job can also go to a pool with more labels. Its [status](http-api.md#pool-fields) has `"available": false`, and the [dashboard](dashboard.md) shows `backend unavailable`. A pool whose backend has too little [free disk space](orbstack.md#free-disk-space) gets no runners in the same way, but keeps `"available": true`.

- **Trying again:** arvm checks the backend again after 10 seconds, and then waits twice as long each time, up to 5 minutes. Once the backend works, arvm logs `Backend is available now`, and its pools get runners within 10 seconds. If its runners are [clones](orbstack.md#cloning-runners-from-a-base), arvm deletes the bases that are no longer needed first.
- **Existing runners:** arvm keeps the runners that it has on such a backend, and does not ask the backend about them. Those that have to be deleted are deleted as soon as it works again. Until then, deleting one by hand fails with `backend <name> is unavailable`.
- **Idle runners:** they may still be running, so they count as runners for waiting jobs. If they are [not connected](architecture.md#runners-that-do-not-connect), arvm removes them after a few minutes, and other pools get runners for these jobs.
- **Mistakes in the configuration:** arvm cannot tell a wrong setup from a host that is down. With several backends, look for errors in the log after a change.

For `incus` and `lxd` backends, arvm lists the instances of the `remote`, and looks up the `project` if there is one. The check fails if the server does not answer, does not trust the user that runs arvm, or does not have the project. The user needs permission to see the instances and settings of the project (`incus project show <remote>:<project>`, or `lxc` for LXD). A client certificate that is [restricted](https://linuxcontainers.org/incus/docs/main/authentication/) to this project has it.

This is only about the start. If a host fails while arvm runs, its runners fail to provision, and the pool is skipped as described [above](#how-jobs-are-shared).

## Incus cluster

Alternatively, join the hosts into an [Incus cluster](https://linuxcontainers.org/incus/docs/main/explanation/clustering/) and treat it as one backend. Incus then decides where each container goes, and you only maintain one pool. A highly available cluster database needs at least three members, so this does not suit two hosts.

```yaml
backends:
  - name: pi-cluster
    type: incus-container
    remote: pi-cluster

pools:
  - name: pi-runners
    backend: pi-cluster
    labels: [self-hosted, linux, arm64]
    instance:
      image: images:ubuntu/22.04
    max_runners: 6
    ephemeral: true
```

- Omit `remote` if arvm runs on a member of the cluster.
- `max_runners` covers the whole cluster, not each member.

## Docker hosts

The `docker` backend takes a Docker host as its `remote`, for example over SSH. Define one backend and one pool per host, as for separate Incus servers. The user that runs arvm needs an SSH key that the host accepts without a prompt.

```yaml
backends:
  - name: pi1-docker
    type: docker
    remote: ssh://pi@pi1
```

## See also

- [Backends](backends.md) - which backends support `remote`
- [Docker](docker.md) - runtimes for the Docker backend
- [Nested containers](nested-containers.md) - Docker inside runners, and Raspberry Pi notes
- [Architecture](architecture.md#scale-sets) - how labels map to scale sets on GitHub
