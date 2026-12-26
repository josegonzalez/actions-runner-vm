# Workflows

GitHub decides from `runs-on` where a job goes, before arvm hears of it. This page shows how to switch to GitHub's runners, and what to set before you use arvm for a public repository.

## Switch to GitHub's runners when arvm is off

While arvm is off, GitHub keeps its jobs queued, and cancels them after 24 hours. With a variable in `runs-on` you can send jobs to GitHub's runners without changing the workflow:

```yaml
jobs:
  test:
    runs-on: ${{ vars.RUNNER || 'ubuntu-latest' }}
```

Use arvm:

```bash
gh variable set RUNNER --body self-hosted
```

Use GitHub's runners:

```bash
gh variable delete RUNNER
```

- The value is a single label that your pool has. If you also have other self-hosted runners, add a label of your own to the pool, such as `arvm`, and use that.
- Only new jobs use the changed value. Cancel jobs that are already queued and run them again.
- `ubuntu-latest` is x64. If your pool is arm64, use a label for GitHub's arm64 runners instead.
- GitHub's runners may cost money for private repositories.
- For all private repositories of an organization, set the variable there: `gh variable set RUNNER --org my-org --body self-hosted`, and `gh variable delete RUNNER --org my-org`. With `--visibility all`, public repositories get it too, so read [Public repositories](#public-repositories) first. With GitHub Free, private repositories cannot use variables of the organization. If a repository has a variable with the same name, that one counts.
- Nothing switches by itself. Do this before you turn the machine off.

## Public repositories

Anyone can open a pull request from a fork, and its jobs run the code and the workflow file of that pull request. On a self-hosted runner this is code from a stranger on your machine and in your network. GitHub advises against self-hosted runners for public repositories. If you use them anyway:

1. **Ask for approval.** In the repository, under Settings, Actions, General, "Approval for running fork pull request workflows from contributors", choose "Require approval for all external contributors". The default only asks for first-time contributors, so one merged typo fix is enough to get past it. Even with this setting, members and owners of the repository and members of its organization need no approval.
2. **Read the whole pull request before you approve it,** above all changes in `.github/workflows`.
3. **Use a backend with VMs.** With containers, a kernel exploit reaches the host. Orbstack machines share one kernel, so it can reach the other machines and get past their isolation. See [Choosing a backend](backends.md#choosing-a-backend).
4. **Keep jobs out of your network.** A VM does not do that by itself: arvm does not block VMs from reaching other machines on your network, or services on the host. Use a firewall or a separate network. With Firecracker, arvm puts rules that accept all traffic from its VMs before yours in iptables' `FORWARD` or `DOCKER-USER` chain, so block that traffic outside the host, or set [`nat: "false"`](firecracker.md#networking) and write all the rules yourself. Set [`api.auth.mode`](http-api.md#authentication) to `required`, also if arvm's API only listens on localhost, since [jobs can still reach it on a Mac](http-api.md#jobs-on-a-mac).
5. **Never run a pull request's code in a `pull_request_target`, `workflow_run` or `issue_comment` workflow,** not even files that the pull request's workflow uploaded. These workflows come from your default branch and can use your secrets, without approval. Since December 2, 2026, GitHub [blocks `pull_request_target`](https://docs.github.com/en/actions/reference/security/securely-using-pull_request_target) in public repositories by default, unless an event policy of yours allows it. It does not block the other two, and GitHub Enterprise Server blocks none of the three by default.
6. **For organizations,** the default runner group does not allow public repositories unless you turn that on. Keep it off, and use a repository scope for the one public repository that needs arvm.
7. **Use a separate GitHub App** that is installed only on the public repository, since its private key is on the host.

8. **Do not set [`keep_failed`](configuration.md#keep-the-machine-of-a-failed-job)** for the pool. A job could fail on purpose, and its processes would keep running with the machine's network.

You can also send the jobs of pull requests from forks to GitHub's runners. This covers the `pull_request`, `pull_request_review` and `pull_request_review_comment` events, which all run the workflow file of the pull request:

```yaml
runs-on: ${{ github.event.pull_request && github.event.pull_request.head.repo.full_name != github.repository && 'ubuntu-latest' || vars.RUNNER || 'ubuntu-latest' }}
```

This keeps the jobs of unchanged workflows off your machine, but does not protect you: a pull request can remove the condition. These jobs still need approval, so do not relax the setting in step 1. Rely on the steps above instead. They lower the risk, but do not remove it.

## See also

- [Getting started](getting-started.md#if-the-job-stays-queued) - what to check if a job stays queued
- [Backends](backends.md#choosing-a-backend) - how far apart each backend keeps jobs
- [Multiple hosts](multiple-hosts.md) - running several arvm servers
- [HTTP API](http-api.md#authentication) - protecting arvm's API
