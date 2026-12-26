# Running as a service

On a Linux host, run arvm as a systemd service so that it starts at boot and restarts after a crash. A server started in a terminal stops when you log out, and GitHub then queues jobs until it is back.

## Install the service

Release archives and the repository both contain a service file, `configs/systemd/arvm.service`. It runs `/usr/local/bin/arvm` as the `arvm` user and reads `/etc/arvm/config.yaml`, so create those first. Run these commands from the directory you extracted the [release archive](getting-started.md#release-archives) to. For a source build, run them from the repository and use `bin/arvm bin/arvmctl` in the first one:

```bash
sudo install arvm arvmctl /usr/local/bin/
sudo useradd --system --home-dir /var/lib/arvm --create-home arvm
sudo chmod 750 /var/lib/arvm
sudo mkdir -p /etc/arvm
sudo cp config.yaml /etc/arvm/config.yaml
sudo cp private-key.pem /etc/arvm/github-app.pem
sudo chown root:arvm /etc/arvm/config.yaml /etc/arvm/github-app.pem
sudo chmod 640 /etc/arvm/config.yaml /etc/arvm/github-app.pem
```

In the configuration, set `private_key_path` to `/etc/arvm/github-app.pem` and leave `data_dir` at its default, `/var/lib/arvm`. The service can only write to that directory. Its mode of 750 keeps other users out, who could otherwise [keep arvm from starting](configuration.md#storage).

Then install and start the service:

```bash
sudo cp configs/systemd/arvm.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now arvm
```

Check that it is running:

```bash
sudo systemctl status arvm
```

If it is not, or if jobs stay queued, [check the setup](command-reference.md#check-the-setup) as the user of the service:

```bash
sudo -H -u arvm /usr/local/bin/arvm doctor --config /etc/arvm/config.yaml
```

If the private key is [encrypted](#encrypt-the-private-key), use [this command](#run-a-command-that-needs-the-key) instead. With the [Firecracker drop-in](firecracker.md#running-under-systemd), the service runs as root, so leave out `-u arvm`. The command runs outside the service. It does not see the service's restrictions, such as `PrivateDevices`, which hides `/dev/kvm`, or another `PATH` or proxy setting.

## Give the service access to a backend

The `arvm` user needs permission to use the backend's command line tool, which your own user may already have. Without it, arvm exits at startup with `failed to initialize backends`, and systemd starts it again. If another backend works, arvm [starts without this one](multiple-hosts.md#hosts-that-are-down) and logs an error.

Access to these tools is usually granted through a group. For Incus on most distributions:

```bash
sudo usermod -aG incus-admin arvm
sudo systemctl restart arvm
```

- For Docker, the group is `docker`. For LXD, it is `lxd`.
- Membership in any of these groups allows full control of the host, so treat the `arvm` user as privileged.
- Remotes and SSH keys belong to a user. Add them as `arvm`, for example with `sudo -u arvm incus remote add pi1 https://pi1:8443`.
- Firecracker needs root and fewer restrictions. See [its drop-in](firecracker.md#running-under-systemd).

## Encrypt the private key

Whoever has a copy of `/etc/arvm/github-app.pem` can act as arvm on GitHub. systemd 250 or later can keep the key encrypted and decrypt it only for the service. `systemctl --version` shows the version. Ubuntu 22.04 has 249, which cannot do this.

- **It helps against copies of the file:** a backup of `/etc`, a file that was copied by mistake, or a disk that was thrown away.
- **Without a TPM, the key that decrypts it is on the same disk,** in `/var/lib/systemd/credential.secret`. A copy of the whole disk then has everything. Full disk encryption helps there.
- **It does not help** against root, against someone who can run programs as `arvm`, or against a job that breaks out of its instance. arvm needs the decrypted key while it runs.
- **The encrypted file only works on this server.** Keep the original in a safe place, such as a password manager. You need it after a new installation or if the TPM is replaced. Without it, create a new key at GitHub.

Encrypt the key, and open a drop-in in an editor:

```bash
sudo systemd-creds encrypt --tpm2-pcrs="" --name=github-app.pem private-key.pem /etc/arvm/github-app.cred
sudo systemctl edit arvm
```

`--tpm2-pcrs=""` only matters on a server with a TPM. Without it, some versions of systemd bind the file to the state of Secure Boot, so that arvm would not start after a change there.

Add this to the drop-in. The name before the colon must be the one from `--name`:

```ini
[Service]
LoadCredentialEncrypted=github-app.pem:/etc/arvm/github-app.cred
```

In `/etc/arvm/config.yaml`, set the path where systemd puts the decrypted key. It has the name of the service in it:

```yaml
github:
  private_key_path: /run/credentials/arvm.service/github-app.pem
```

Restart arvm, and check that it is running:

```bash
sudo systemctl restart arvm
sudo systemctl status arvm
```

Then delete the plain files, `private-key.pem` and `/etc/arvm/github-app.pem`. If the key was stored there before, older backups still have it. In that case, create a new key at GitHub, encrypt that one, and delete the old key at GitHub.

- **To replace the key,** encrypt the new one to the same file and restart arvm. A [reload](#restart-and-update) does not read it again.
- **Other secrets** work the same way, each with its own `LoadCredentialEncrypted=` line: the files at `gitea.token_path` and `api.tls.key_file`. If `config.yaml` has a secret itself, it can be a credential too, with a drop-in that [starts arvm](#change-the-service) with `--config /run/credentials/arvm.service/config.yaml`. A change of the configuration then needs a restart instead of a reload.
- **If systemd cannot decrypt a file,** arvm does not start. `systemctl status arvm` shows `243/CREDENTIALS`, and systemd tries again every 5 seconds. `journalctl -u arvm` has the reason, but not always the name of the file. The messages depend on the version of systemd. For example, `Embedded credential name ... does not match` or `Name in credential doesn't match expectations` means that it was encrypted with another `--name`, and `Decryption failed` that it was encrypted on another server or before a new installation. A message with only `Failed to set up credentials` can mean that the file is missing.

### Run a command that needs the key

`arvm doctor` and `arvm scale-set prune` read the key too, but systemd only decrypts it for the service. This runs a command with the same credential, also while the service is stopped:

```bash
sudo systemd-run --collect --wait --pipe --unit=arvm-command \
  -p User=arvm -p Group=arvm \
  -p LoadCredentialEncrypted=github-app.pem:/etc/arvm/github-app.cred \
  -p BindReadOnlyPaths=/run/credentials/arvm-command.service:/run/credentials/arvm.service \
  /usr/local/bin/arvm doctor --config /etc/arvm/config.yaml
```

- Add each `LoadCredentialEncrypted=` that the service has. `arvm doctor` checks nothing else if it cannot read a file for `api.tls`.
- For a command that asks a question, such as `arvm scale-set prune`, use `--pty` instead of `--pipe`.
- With the [Firecracker drop-in](firecracker.md#running-under-systemd), leave out `-p User=arvm -p Group=arvm`.
- `arvmctl config validate`, `arvm token` and `arvm database` do not read the key, so they need none of this unless `config.yaml` is a credential.

## Read the logs

arvm logs to standard output, which systemd collects:

```bash
journalctl -u arvm -f
```

To get a message when something is wrong, see [Messages about problems](notifications.md).

## Change the service

Use a drop-in instead of editing the installed file, so that your changes survive an update. This opens one in an editor:

```bash
sudo systemctl edit arvm
```

For example, to read the configuration from another path. The empty `ExecStart=` is needed to replace the command instead of adding a second one:

```ini
[Service]
ExecStart=
ExecStart=/usr/local/bin/arvm serve --config /srv/arvm/config.yaml
```

## Restart and update

Restart arvm after changing its configuration:

```bash
sudo systemctl restart arvm
```

During a restart, GitHub keeps new jobs queued. Runners that were still being set up are deleted and replaced. What happens to running jobs depends on the backend:

- Incus, LXD and Docker instances run outside the service, so their jobs continue.
- Firecracker VMs are stopped, unless you use the drop-in above.

To update arvm or the host without stopping jobs, [pause](command-reference.md#pause) arvm and wait for its runners first:

```bash
arvmctl pause --wait && sudo systemctl stop arvm
# update and restart the host
arvmctl resume
```

Keep `&&` between the first two commands, so that arvm is not stopped if waiting fails while jobs still run.

arvm stays paused after the restart until you resume it. If the service starts with the host, `resume` is enough. Otherwise, start it first. Stopping the service does not wait for jobs by itself.

For a [few settings](configuration.md#reload-settings-without-a-restart), such as `log_level` and `max_runners`, a reload is enough:

```bash
sudo systemctl reload arvm
```

It only sends a signal, so [look at the log](configuration.md#reload-settings-without-a-restart) for the result. With `log_level: warn` or `error`, no message means that it worked. In the first moments of a start, the signal ends arvm, and systemd starts it again.

If you installed an earlier version of arvm, update the program and restart it before you copy the new service file, since older versions end at this signal. Then make systemd read the file:

```bash
sudo cp configs/systemd/arvm.service /etc/systemd/system/
sudo systemctl daemon-reload
```

## See also

- [Configuration](configuration.md) - the file the service reads
- [HTTP API](http-api.md#create-the-first-token) - create an API token for the service
- [Firecracker](firecracker.md#running-under-systemd) - the options that backend needs
- [Architecture](architecture.md#cleaning-up) - how arvm recovers after a restart
