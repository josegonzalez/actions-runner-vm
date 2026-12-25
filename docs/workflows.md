# Workflows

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
- For all repositories of an organization, set the variable there: `gh variable set RUNNER --org my-org --visibility all --body self-hosted`, and `gh variable delete RUNNER --org my-org`. Without `--visibility all`, public repositories do not get it and use GitHub's runners. With GitHub Free, private repositories cannot use variables of the organization. If a repository has a variable with the same name, that one counts.
- Nothing switches by itself. Do this before you turn the machine off.

## Public repositories

Anyone can open a pull request from a fork, and its jobs run the code and the workflow file of that pull request. On a self-hosted runner this is code from a stranger on your machine and in your network. GitHub advises against self-hosted runners for public repositories. If you use them anyway:

1. **Ask for approval.** In the repository, under Settings, Actions, General, "Approval for running fork pull request workflows from contributors", choose "Require approval for all external contributors". The default only asks for first-time contributors, so one merged typo fix is enough to get past it.
2. **Read the whole pull request before you approve it,** above all changes in `.github/workflows`.
3. **Use a backend with VMs.** With containers, a kernel exploit reaches the host. Orbstack machines share one kernel, so it can reach the other machines and get past their isolation. See [Choosing a backend](backends.md#choosing-a-backend).
4. **Do not run code of a pull request in a `pull_request_target` workflow.** GitHub blocks these workflows in public repositories by default. Where they do run, they run without approval, with your secrets.
5. **For organizations,** the default runner group does not allow public repositories unless you turn that on. Keep it off, and use a repository scope for the one public repository that needs arvm.

You can also send pull requests from forks to GitHub's runners:

```yaml
runs-on: ${{ github.event_name == 'pull_request' && github.event.pull_request.head.repo.full_name != github.repository && 'ubuntu-latest' || vars.RUNNER || 'ubuntu-latest' }}
```

This saves approvals for harmless pull requests, but does not protect you: a pull request can remove the condition. Only the settings above do.
