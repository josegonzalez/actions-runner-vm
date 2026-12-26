# Web dashboard

The server can serve a web dashboard on the same address as the [HTTP API](http-api.md). It shows runners, pools, jobs and tokens, and can do everything that the API and [`arvmctl`](command-reference.md#arvmctl) can do:

| Page | What it does |
|------|--------------|
| Overview | The queue size, the active jobs, and each pool's runners by state. These are the numbers of the [state metrics](http-api.md#state). [Pause and resume](command-reference.md#pause) arvm. |
| Runners | List runners, filtered by pool and state. A runner's page shows its current job, why it failed, until when the [machine of a failed job](configuration.md#keep-the-machine-of-a-failed-job) is kept, and its logs, which it can follow live. Delete runners. |
| Pools | List pools with their runner counts. Enable and disable them. `backend unavailable` means that the backend of a pool [did not work](multiple-hosts.md#hosts-that-are-down) when arvm started. The overview shows it too. |
| Jobs | List jobs, filtered by pool and by `since`, a duration such as `24h`, the default, `7d` or `1d12h`. A job's name links to its [run on GitHub](#jobs). |
| Tokens | List, create and revoke [tokens](http-api.md#authentication). A new token is shown once, with its end if it [expires](http-api.md#use-a-token). |
| Configuration check | Paste a configuration in YAML, TOML or JSON to list its mistakes, like [`arvmctl config validate`](command-reference.md#configuration-files). It is not saved, and files that it names are not read. One configuration is checked at a time. Up to 4 others wait, for at most 10 seconds. More fail at once. |

The overview, runner, pool and job tables reload every 5 seconds while the page is visible. Every page shows the server's version at the bottom, and whether arvm [can get jobs](http-api.md#check-the-connection-to-github-and-gitea) as its health: `ok`, or `no connection to GitHub`, `no connection to Gitea` or `no connection to GitHub and Gitea`. Without permission to read, or at a [host name that needs a sign-in](#address), it only says `not ready`. This is from when the page was loaded.

While arvm is [paused](command-reference.md#pause), every page shows since when, but like the health only with permission to read. The button to pause or resume does not ask for a confirmation, since no job is lost.

![The overview, with each pool's runners by state](images/dashboard/overview.png)

## Turn it on

The dashboard is off by default. Turn it on in the [configuration](configuration.md#api) and restart arvm:

```yaml
api:
  listen: 127.0.0.1:8443
  dashboard:
    enabled: true
```

Then open `http://localhost:8443/` in a browser. The dashboard is served at `/`, and its styles and scripts under `/static/`. `/health`, `/ready` and the API under `/api/v1/` work as before.

The pages work without JavaScript. With it, buttons act without reloading the page, and logs can be followed. The dashboard loads nothing from other sites.

## Sign in

The dashboard follows `api.auth.mode` and the token's [scopes](http-api.md#scopes), as the API does. On a Mac, the default mode is `required` [with most backends](http-api.md#jobs-on-a-mac). To sign in, paste an arvm API token on the sign-in page. Create one with [`arvm token create`](http-api.md#create-the-first-token) or `arvmctl token create`.

![The sign-in page](images/dashboard/signin.png)

| Mode | Without signing in | Signed in |
|------|--------------------|-----------|
| `none` | Every page except tokens, at an [allowed address](#address). | Every page. The token pages need the `admin` scope. |
| `optional` | Every page except tokens, at an [allowed address](#address). | Limited to the token's scopes. |
| `required` | Only the sign-in page. | Limited to the token's scopes. |

- **Tokens:** the token pages need a token with the `admin` scope in every mode, as in the API.
- **Buttons:** pages hide the buttons that the token cannot use. In `none` mode a token's scopes are ignored, except for the token pages, so every button is shown.
- **Session:** the browser keeps the token in a cookie until it closes, or until you sign out. The cookie cannot be read by scripts, is only sent to this server, and is only sent over HTTPS when [TLS](configuration.md#api) is enabled.
- **Revoked and expired tokens:** the token is checked on every request, so the session ends on the next request after the token was revoked or has expired. Logs that are being followed keep streaming until the page stops following them, as with the API.
- **Last use:** dashboard requests update the token's `last_used_at`, at most once a minute.
- **Other sites:** the dashboard rejects forms and other requests sent from other sites, but links to its pages work. That means that a site can also [open a page itself](http-api.md#requests-without-a-token). Over plain HTTP to another address than `localhost`, it can only recognize [some requests that read](http-api.md#requests-without-a-token).

The API itself still only reads the `Authorization` header. Signing in to the dashboard does not let other programs use the API without a token.

### Address

In `none` and `optional` mode, you can use the dashboard without signing in when you open it over plain HTTP at an IP address, `localhost`, a name that ends in `.localhost`, or a name in [`api.allowed_hosts`](configuration.md#api). At another name, such as `http://runner-host:8443/`, it answers `403 Forbidden` until you sign in. With [TLS](configuration.md#api), any name works.

This is the same check as for [API requests without a token](http-api.md#requests-without-a-token), except that signing in is also enough in `none` mode.

## Pages

### Runners

The runner list can be filtered by pool and state.

![The runner list](images/dashboard/runners.png)

A runner's page shows why it failed.

![A failed runner](images/dashboard/runner.png)

Its logs can be followed live.

![A runner's logs, followed live](images/dashboard/logs.png)

### Pools

![The pool list, with enable and disable buttons](images/dashboard/pools.png)

### Jobs

A job's name links to its workflow run on GitHub, here and on the page of the runner that has the job. The link leads to the whole run, not to the single job. The name is plain text if arvm does not know the run or its repository, and for jobs from before the [GitHub server was changed](configuration.md#changing-the-server). A runner's page shows the job's number if arvm has no record of the job.

The column "Resources" shows [what a job used](backends.md#choose-limits), once it is over: the average number of CPUs, the most memory and the disk space. Numbers that arvm does not know are left out.

![The job list for the last 7 days](images/dashboard/jobs.png)

### Usage

This page shows how many minutes the jobs of each repository used in the last 24 hours, 7 days or 30 days, and the time since when arvm has the jobs. The cost only appears if a pool has a [`price_per_minute`](configuration.md#estimated-costs). It is a rough estimate. Point at a long name that is cut to see all of it.

![The usage of repositories in the last 30 days](images/dashboard/usage.png)

### Tokens

**Expires in** takes a duration such as `12h`, `7d` or `1d12h`. Leave it empty for a token that does not expire. Expired tokens stay in the list, like revoked ones.

![The token list and create form](images/dashboard/tokens.png)

### Configuration check

![A configuration that passed the check](images/dashboard/config.png)

## Colour mode

The dashboard has a light and a dark mode. It follows the system's setting until you pick one with the button in the top bar, and then remembers your choice in this browser. Without JavaScript it is always light.

![The overview in dark mode](images/dashboard/overview-dark.png)

## Remote access

The advice for the [API](http-api.md#remote-access) applies, since the dashboard is on the same address. Over plain HTTP, anyone on the network path can read the token that the browser sends. Keep `listen` on localhost and use an SSH tunnel:

```bash
ssh -L 8443:localhost:8443 my-host
```

Then open `http://localhost:8443/`. To listen on another address, set the mode to `required` and either enable [TLS](configuration.md#api) or use a reverse proxy that serves HTTPS. On a Mac, some [jobs can reach `localhost`](http-api.md#jobs-on-a-mac) too.

## See also

- [HTTP API](http-api.md) - the same operations for scripts, and what the authentication modes protect
- [Configuration](configuration.md#api) - address, authentication mode, TLS and the dashboard
- [Command reference](command-reference.md) - the same operations from the command line
