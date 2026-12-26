# Messages about problems

When runners cannot start or GitHub does not answer, jobs stay queued. arvm logs the reason, and it can also send a message to a chat or to your own program.

## Set it up

Set the address of a webhook, which gets each message as `{"text": "..."}`:

```yaml
notifications:
  webhook_url: https://hooks.slack.com/services/<your-webhook>
```

- **Slack:** create an [incoming webhook](https://docs.slack.dev/messaging/sending-messages-using-incoming-webhooks) and use its address.
- **Discord:** create a webhook for a channel and add `/slack` to its address, so that it [takes messages in Slack's format](https://docs.discord.com/developers/resources/webhook#execute-slackcompatible-webhook). For example, `https://discord.com/api/webhooks/<your-webhook>/slack`.
- **Others:** anything that takes a `POST` with this JSON and answers with a status from 200 to 299.

Send one test message with the same configuration as the server, and look whether it arrives:

```bash
arvm webhook test --config config.yaml
```

For the [service](systemd.md), run `sudo -u arvm arvm webhook test`. If sending fails, the command says what kind of failure it was, and exits with code 1. Then restart arvm, since a [reload](configuration.md#reload-settings-without-a-restart) does not change this setting.

- **The address is a secret.** Anyone who knows it can send messages to your channel. arvm does not show it in errors, the log or `arvm doctor`, and neither its host. The log only has the kind of failure, such as the status of the answer.
- **With `http://`,** others in the network can read the address and the messages. arvm warns about that at startup, and [`arvm doctor`](command-reference.md#check-the-setup) too, unless the host is the same machine. It can be fine in a network that you trust.
- **What the messages contain:** the names of the machine, pools and backends, and the ID of a runner. They never contain error texts, since those can have the output of scripts.

## What arvm reports

A problem has to last for at least 10 minutes. There is one message when it is reported and one when it ends:

```text
arvm on build-host-1:
- GitHub has not answered requests for jobs for 10 minutes.
- Pool linux: runners fail to start (5 times in a row). See: arvmctl runner logs 7eff97b0-3c55-4f0e-9d0c-5a1f3c7b2e10
```

| Problem | Begins | Ends |
|---------|--------|------|
| GitHub or Gitea does not answer | There was no answer to a request for jobs for 10 minutes. For Gitea, `gitea.poll_interval` comes on top. A long [rate limit](http-api.md#check-the-connection-to-github-and-gitea) counts too. | It answers again, GitHub for all scale sets. |
| A backend is not available | It did not work when arvm started, and has not worked for 10 minutes since. Only if enabled pools use it. | It works. |
| Runners of a pool fail to start | At least three failed in a row, and there were at least 10 minutes between the first and the last failure. For Gitea, `gitea.poll_interval` comes on top. Runners that fail together count once. | A runner of the pool starts. |

- **Without new jobs,** arvm does not start runners, so it cannot know whether a pool works. A few failures within less than 10 minutes are therefore not reported, however long ago they were. A problem that was reported stays until a runner starts. If no jobs come for 3 hours, arvm drops it without a message, and the next failures count from the beginning.
- **Paused arvm, disabled pools:** arvm reports nothing new about pools and backends then, and drops what it reported without a message. The failures of a pool count from the beginning when it is used again. The same applies to pools that are no longer in the configuration.
- **If GitHub or Gitea does not answer,** arvm does not report the pools that need it too.
- **If a backend stops working later,** the runners on it fail, so arvm reports the pools.
- **Not reported:** failed jobs, about which GitHub can tell you itself, lost runners, jobs that wait since all runners are busy, and [kept machines](configuration.md#keep-the-machine-of-a-failed-job).

## How often

- arvm checks once a minute, and sends at most one message for everything that has changed. It has at most 10 lines about problems, and then the number of the others.
- The beginning of the same problem is reported at most once an hour. If it comes back earlier, arvm reports it when the hour is over, if it still exists then.
- arvm remembers in its database what it reported. A restart neither repeats a message nor loses the end of a problem. Without `webhook_url`, arvm forgets all of that when it starts.
- A request may take 10 seconds, and never delays runners. arvm does not follow redirects. If a request fails, arvm tries again every minute while there is something to report, and logs a warning for the first failure in a row. If only the answer got lost, a message can arrive twice.

## When arvm itself is down

arvm cannot tell you that it does not run or that its machine has no network. These help:

- **A check from another machine** of [`/ready`](http-api.md#check-the-connection-to-github-and-gitea), or of `/health`, which only says that arvm runs.
- **Regular calls to a service that raises an alarm when they stop.** This also works for a machine that nobody can reach. For example, with `cron` every 5 minutes, where `<address>` is what the service gave you:

  ```text
  */5 * * * * curl -fsS --max-time 5 -o /dev/null http://localhost:8443/ready && curl -fsS --max-time 10 -o /dev/null <address>
  ```

- **systemd,** if arvm ends with an error or crashes, as follows.

### Let systemd send a message

The [service](systemd.md) starts arvm again after each failure. systemd can also send a message then, at most one an hour.

Save the address in a file that only root can read, for example `/etc/arvm/webhook.curl` with the mode 600:

```text
url = "https://hooks.slack.com/services/<your-webhook>"
header = "Content-Type: application/json"
```

Create `/etc/systemd/system/arvm-failed.service`:

```ini
[Unit]
Description=Tell that arvm has failed
StartLimitIntervalSec=1h
StartLimitBurst=1

[Service]
Type=oneshot
ExecStart=/usr/bin/curl -fsS --max-time 10 --config /etc/arvm/webhook.curl --data "{\"text\": \"arvm on %H has failed. See: journalctl -u arvm\"}"
```

Then run `sudo systemctl edit arvm` and add:

```ini
[Unit]
OnFailure=arvm-failed.service

[Service]
ExecStopPost=+/bin/sh -c '[ "$SERVICE_RESULT" = success ] || systemctl start --no-block arvm-failed'
```

- **Both settings are needed.** Some versions of systemd, such as 252 in Debian 12, do not use `OnFailure=` as long as they start the service again. `ExecStopPost=` works with all of them, and `OnFailure=` makes systemd remember the limit of one message an hour.
- **Stopping or restarting arvm** with `systemctl` sends no message.
- **To test it,** run `sudo systemctl start arvm-failed`. That counts for the limit, so run `sudo systemctl reset-failed arvm-failed` after it.

## See also

- [HTTP API](http-api.md#scrape-with-prometheus) - metrics and alerting rules, for more than these problems
- [Command reference](command-reference.md#check-the-setup) - `arvm doctor` finds what is wrong
- [Architecture](architecture.md#runners-that-do-not-connect) - why runners fail to start
