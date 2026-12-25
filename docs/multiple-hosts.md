# Multiple hosts

A single arvm server can create runners on several machines, such as a group of Raspberry Pis. Use this when one host cannot run enough jobs at once.

Running one arvm server per host also works, but each then needs its own [`scale_set_prefix`](configuration.md#github), and GitHub decides which one gets a job without knowing how busy the hosts are. A single server sees every host and sends each job to the one with the most room. Each server needs its own database: arvm does not start while another server on the same machine uses its [`database.path`](configuration.md#storage).

If you run one server per host in the same repository or organization:

- Give each its own `scale_set_prefix`. Two servers with the same prefix and labels compete for one scale set.
- Give each its own data directory. Never run two servers with the same one, since arvm deletes the other's unfinished runners when it starts.
- Give each its own private key of the GitHub App, so that you can revoke one alone.
- Use different labels if a job must run on a certain host. With the same labels, GitHub may give a job to a host that is full while another is free.
- A host that is off may keep jobs that GitHub has already assigned to it. They can wait even if another host is free.

## Separate Incus servers

This suits hosts that should stay independent. If one fails, the others continue.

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

Pools share jobs when they have the same set of labels. Their order and case do not matter.

- A new runner goes to the pool with the most free capacity, which is `max_runners` minus its current runners.
- Once a pool is full, its jobs go to the others. When all are full, jobs wait on GitHub.
- Each pool's `max_runners` is the limit for that host. Set it to what the host can handle.
- A pool whose runners fail to provision is skipped for 10 seconds. The delay doubles with each further failure, up to 5 minutes.
- Pools with different labels do not share jobs, even if a job matches both. GitHub then picks one of them.

To take a host out for maintenance, disable its pool and wait for its busy runners to finish:

```bash
arvmctl pool disable pi1-runners
arvmctl pool status pi1-runners
```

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
- [Nested containers](nested-containers.md) - runtimes for the Docker backend, and Raspberry Pi notes
- [Architecture](architecture.md#scale-sets) - how labels map to scale sets on GitHub
