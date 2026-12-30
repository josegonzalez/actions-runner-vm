//go:build integration

package runner

// The scripts that prepare an instance need root and real users, so this test runs them
// in containers. It needs a Docker daemon, access to the internet and one image:
//
//	ARVM_IT_USER_IMAGE  image of most instances, see testdata/user/Dockerfile

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/docker"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/jobusage"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// Images without sudo. That of Fedora has no setpriv either.
const (
	itPlainImage  = "ubuntu:24.04"
	itFedoraImage = "fedora:43"
)

// itExecLimit is the time that a command in an instance has.
const itExecLimit = 3 * time.Minute

// itContainer is a backend with one instance, which is a container.
type itContainer struct {
	types.Backend
	name string
	exec []string // Options
}

func (c itContainer) Type() types.BackendType { return types.BackendDocker }

func (c itContainer) Exec(ctx context.Context, id string, cmd []string, stdin io.Reader) (*types.ExecResult, error) {
	limited, cancel := context.WithTimeout(ctx, itExecLimit)
	defer cancel()
	result, err := docker.Run(limited, func(args ...string) *exec.Cmd {
		return exec.CommandContext(limited, "docker", slices.Insert(args, 1, c.exec...)...)
	}, id, cmd, stdin)
	if limited.Err() != nil && ctx.Err() == nil {
		return nil, fmt.Errorf("%w after %s, processes:\n%s", limited.Err(), itExecLimit, c.processes(ctx, id))
	}
	return result, err
}

// processes returns the processes of a container, and what each of them waits for.
func (c itContainer) processes(ctx context.Context, id string) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "docker", "top", id, "-eo", "pid,user,stat,wchan:20,args").CombinedOutput()
	if err != nil {
		return fmt.Sprintf("docker top failed: %v: %s", err, output)
	}
	return string(output)
}

// sh runs a script as root and returns its output.
func (c itContainer) sh(t *testing.T, script string) string {
	t.Helper()
	c.exec = []string{"--user", "0"}
	result, err := c.Exec(t.Context(), c.name, []string{"bash", "-c", script}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.ExitCode != 0 {
		t.Fatalf("%s failed with exit code %d: %s%s", script, result.ExitCode, result.Stdout, result.Stderr)
	}
	return strings.TrimSpace(result.Stdout)
}

// itPrepare adds a runner that can be downloaded, whose files belong to the ID 1001 as in
// GitHub's archive. curl stands in for the network. The runner writes down what a job can
// find out about its user.
const itPrepare = `set -e
mkdir -p /srv/new/bin /srv/new/externals/node24/bin /srv/hooks
cd /srv/new
cat >run.sh <<'EOF'
#!/bin/bash
{
  id -un
  id -nG
  echo "$HOME $USER $LOGNAME $SHELL"
  echo "session=$XDG_RUNTIME_DIR,$DBUS_SESSION_BUS_ADDRESS"
  echo "root=$RUNNER_ALLOW_RUNASROOT X=$X jit=$ACTIONS_RUNNER_INPUT_JITCONFIG"
  sudo -n id -u
  mkdir -p _diag _work && touch _diag/a _work/a own && echo runner directory
  mkdir -p /opt/hostedtoolcache/tool && echo tool cache
  touch "$HOME/new" && echo home
  echo key >.credentials_rsaparams && echo credentials
  cat /proc/[0-9]*/cmdline 2>/dev/null | tr '\0' ' ' | grep -c 'jit[s]ecret'
} >/tmp/report.new 2>&1
echo a line
mv /tmp/report.new /tmp/report
EOF
# The real one also writes a log for this
printf '#!/bin/sh\nmkdir -p _diag && touch _diag/version.log\necho 9.9.9\n' >bin/Runner.Listener
printf '#!/bin/sh\n' >bin/installdependencies.sh
printf '#!/bin/sh\n' >bin/Runner.Worker
printf '#!/bin/sh\n' >externals/node24/bin/node
touch run-helper.sh.template
chmod -R 0755 .
chown -R 1001:1001 .
tar czf /srv/runner.tar.gz .
cat >/usr/local/bin/curl <<'EOF'
#!/bin/bash
echo download >>/srv/downloads
cp /srv/runner.tar.gz "$3"
EOF
chmod 0755 /usr/local/bin/curl
touch /srv/downloads
`

// itGitea adds gitea-runner to the image, which reads and changes its registration.
const itGitea = `mkdir -p /home/runner/gitea-runner && cd /home/runner/gitea-runner
{ printf '#!/bin/bash\nif [ "$1" = --version ]; then echo gitea-runner version v9.9.9; exit; fi\n[ "$(cat .runner)" = jitsecret ] && echo >>.runner && export ACTIONS_RUNNER_INPUT_JITCONFIG=jitsecret\n'; tail -n +2 /srv/new/run.sh; } >gitea-runner
chmod 0755 gitea-runner`

// itOpenHome adds a runner to the image in a home that others can enter, as in Debian 12.
// itReadKey reads the key of the runner as such a user, and then as root.
const (
	itOpenHome = "useradd -m other; useradd -m -s /bin/bash -u 1500 runner; chmod 0755 /home/runner; touch /srv/target; cp -a /srv/new /home/runner/actions-runner; cd /home/runner/actions-runner; "
	itReadKey  = `cd /home/runner/actions-runner; stat -c '%a %U' .credentials_rsaparams
as_other() { setpriv --reuid=other --regid=other --clear-groups "$@"; }
as_other cat run.sh >/dev/null && echo has access
! as_other cat .credentials_rsaparams 2>/dev/null
cat .credentials_rsaparams; wc -c </srv/target`
)

// itReport is what the runner writes down if it works. groups are those of the
// user, and x is a variable.
func itReport(user, home, groups, x string) string {
	return strings.Join([]string{user, groups, home + " " + user + " " + user + " /bin/bash", "session=,", "root= X=" + x + " jit=jitsecret", "0", "runner directory", "tool cache", "home", "credentials", "0"}, "\n")
}

func TestIntegration_User(t *testing.T) {
	image := os.Getenv("ARVM_IT_USER_IMAGE")
	if image == "" {
		t.Skip("ARVM_IT_USER_IMAGE is not set")
	}
	const (
		cannot  = "the ID must be at least 1000 and the home directly below /home. Change the user in the image, or set instance.user to root"
		give    = "Give it to runner in the image, or set instance.user to root"
		noSudo  = "could not install sudo and util-linux. Add them to the image, or set instance.user to root"
		noGroup = "Docker is installed, but the group docker is missing. Add it to the image, or set instance.user to root"
		docker  = "printf '#!/bin/sh\\n' >/usr/local/bin/docker; chmod 0755 /usr/local/bin/docker\n"
		// Files whose owners must stay if there is an error
		owned = "find / -xdev \\( -path /proc -o -path /srv -o -path /tmp \\) -prune -o -uid 0 -print | grep -v -e /etc -e /var | sort | sha256sum"
	)
	works := itReport("runner", "/home/runner", "runner", "")
	// linked adds a runner in a linked folder of the user to the image, and other a tool
	// cache in which the user cannot write
	const (
		linked      = "useradd -m -s /bin/bash -u 1001 runner; cp -a /srv/new /srv/target; ln -s /srv/target /home/runner/actions-runner; cd /srv/target; "
		other       = "mkdir -m 0755 /srv/other; chown 1234 /srv/other; ln -s /srv/other /opt/hostedtoolcache; "
		inImage     = "useradd -m -s /bin/bash -u 1001 runner; cp -a /srv/new /home/runner/actions-runner; cd /home/runner/actions-runner; "
		otherCannot = "runner cannot write to /opt/hostedtoolcache, a link to /srv/other, which belongs to UNKNOWN (ID 1234). " + give
	)
	const cannotCreate = "runner cannot create the tool cache /x/y: mkdir: cannot create directory '/x': Permission denied. Create it in the image and give it to runner, or set instance.user to root"
	noTools := strings.Replace(works, "tool cache", "mkdir: cannot create directory '/opt/hostedtoolcache': Permission denied", 1)
	noToolCache := strings.Replace(works, "tool cache", "mkdir: cannot create directory '/opt/hostedtoolcache/tool': Permission denied", 1)
	for _, tc := range []struct {
		name      string
		image     string // The one with sudo if empty
		network   string
		user      string // runner if empty
		provider  string
		nested    bool
		env       []string          // Of the instance
		pool      map[string]string // The variables of the pool
		hook      string            // The hook before a job
		container []string          // More options for the container
		before    string            // Changes the image, as root
		setup     string            // The setup script
		fails     string
		report    string // Of the runner, works if empty
		check     string // A script that runs afterwards
		want      string // Its output
	}{
		{name: "new user", check: "id -u runner; cat /etc/sudoers.d/arvm; stat -c '%a %U' /etc/sudoers.d/arvm; wc -l </srv/downloads; cat /var/log/arvm-runner.log; stat -c %U /var/log/arvm-runner.log; cd /home/runner/actions-runner; cat .setup_info; stat -c %U .setup_info",
			want: "1001\nrunner ALL=(ALL) NOPASSWD:ALL\n440 root\n1\na line\nroot\ndetails\nrunner"},
		{name: "ID 1001 is taken", before: "useradd -m -u 1001 other", check: "id -u runner; stat -c %u /home/runner/actions-runner/bin/Runner.Listener", want: "1002\n1002"},
		{name: "existing user", user: "ubuntu", report: itReport("ubuntu", "/home/ubuntu", "ubuntu adm dialout cdrom floppy sudo audio dip video plugdev", ""),
			check: "id -u ubuntu; ! id runner 2>/dev/null; stat -c %u /home/ubuntu/actions-runner/bin/Runner.Listener", want: "1000\n1000"},
		{name: "group without a user", before: "groupadd -g 1500 runner", check: "id -u runner; id -g runner", want: "1001\n1500"},
		{name: "home without a user", before: "mkdir -p /home/runner/dir", check: "stat -c %U /home/runner /home/runner/dir", want: "runner\nrunner"},
		{name: "user without a home", before: "useradd -s /bin/bash runner", check: "stat -c %U /home/runner", want: "runner"},
		{name: "root under another name", user: "toor", before: "useradd -o -u 0 -m toor", fails: "cannot run jobs as toor (ID 0, home /home/toor): " + cannot},
		{name: "daemon", user: "daemon", fails: "cannot run jobs as daemon (ID 1, home /usr/sbin): " + cannot},
		{name: "nobody", user: "nobody", fails: "cannot run jobs as nobody (ID 65534, home /nonexistent): " + cannot},
		{name: "system user", before: "useradd -m -u 999 runner", fails: "cannot run jobs as runner (ID 999, home /home/runner): " + cannot},
		{name: "home elsewhere", before: "useradd -m -d /runner -u 1001 runner", fails: "cannot run jobs as runner (ID 1001, home /runner): " + cannot},
		{name: "no sudo", image: itPlainImage},
		{name: "no sudo and no setpriv", image: itFedoraImage},
		{name: "no sudo and no network", image: itPlainImage, network: "none", fails: noSudo},
		{name: "no package manager", image: itPlainImage, before: "rm /usr/bin/apt-get", fails: noSudo},
		{name: "package manager is locked", image: itPlainImage, before: `cat >/usr/local/bin/apt-get <<'EOF'
#!/bin/bash
echo try >>/srv/tries
case "$(wc -l </srv/tries)" in
  1) echo 'E: Could not get lock /var/lib/apt/lists/lock. It is held by process 1 (apt-get)' >&2; exit 100 ;;
  2) echo 'E: Unable to acquire the dpkg frontend lock (/var/lib/dpkg/lock-frontend), is another process using it?' >&2; exit 100 ;;
esac
exec /usr/bin/apt-get "$@"
EOF
chmod 0755 /usr/local/bin/apt-get
`, check: "wc -l </srv/tries", want: "4"},
		{name: "sudoers does not include the directory", before: "sed -i /includedir/d /etc/sudoers", fails: "sudo does not work without a password for runner: "},
		{name: "group docker", before: "groupadd docker", report: itReport("runner", "/home/runner", "runner docker", "")},
		{name: "setup script adds the group docker", setup: "#!/bin/bash\ngroupadd docker\n", report: itReport("runner", "/home/runner", "runner docker", "")},
		{name: "nested", nested: true, before: docker + "groupadd docker", report: itReport("runner", "/home/runner", "runner docker", "")},
		{name: "nested without the group docker", nested: true, before: docker, fails: noGroup},
		{name: "Docker without the group, not nested", before: docker},
		{name: "runner in the image", before: "useradd -m -s /bin/bash -u 1001 runner; cp -a /srv/new /home/runner/actions-runner", check: "wc -l </srv/downloads", want: "0"},
		{name: "runner in the image of another ID", before: "useradd -m -s /bin/bash -u 1500 runner; cp -a /srv/new /home/runner/actions-runner", check: "wc -l </srv/downloads; stat -c %u /home/runner/actions-runner/bin/Runner.Listener", want: "0\n1500"},
		{name: "runner of root in the image", before: "cp -a /srv/new /root/actions-runner", check: "wc -l </srv/downloads", want: "1"},
		{
			name:   "owners",
			before: "useradd -m -s /bin/bash -u 1001 runner; touch /home/runner/c /home/runner/d; chown 1234 /home/runner/c; chown runner:users /home/runner/d; mkdir -p /opt/hostedtoolcache/x; chown 1234 /opt/hostedtoolcache/x",
			setup:  "#!/bin/bash\ntouch /home/runner/a /opt/hostedtoolcache/b\nln -s /etc/passwd /home/runner/l\nln -s /etc /home/runner/m\n",
			check:  "cd /home/runner; stat -c '%u %g' a /opt/hostedtoolcache /opt/hostedtoolcache/b l m c d /etc/passwd /etc /etc/hostname; stat -c %u /opt/hostedtoolcache/x",
			want:   "1001 1001\n1001 1001\n1001 1001\n1001 1001\n1001 1001\n1234 0\n1001 100\n0 0\n0 0\n0 0\n1234",
		},
		{name: "tool cache deleted after the preparation", setup: "#!/bin/bash\nrm -rf /opt/hostedtoolcache\n", check: "stat -c %U /opt/hostedtoolcache", want: "runner"},
		{name: "variables", before: "printf 'HOME=/x\\nUSER=x\\nLOGNAME=x\\nSHELL=/x\\nX=1\\n' >/etc/environment", report: itReport("runner", "/home/runner", "runner", "1")},
		{name: "variables and hook of the pool", before: "printf 'X=1\\n' >/etc/environment", pool: map[string]string{"X": " jitsecret 'a' $HOME"}, hook: "id -un\necho \"$1\"\nfalse\necho not reached\n",
			report: itReport("runner", "/home/runner", "runner", " jitsecret 'a' $HOME"),
			check:  "cd /opt/arvm; stat -c '%n %U %a' . *; setpriv --reuid=runner --regid=runner --init-groups bash -e /opt/arvm/job-started.sh x || echo failed", want: ". root 755\njob-started.sh root 755\nrunner\nx\nfailed"},
		{name: "variables with root", user: config.RootUser, pool: map[string]string{"X": "2"},
			report: "root\nroot\n/root   /bin/bash\nsession=,\nroot=1 X=2 jit=jitsecret\n0\nrunner directory\ntool cache\nhome\ncredentials\n0"},
		{name: "tool cache of the pool", pool: map[string]string{"AGENT_TOOLSDIRECTORY": "/opt/hostedtoolcache"}, check: "stat -c %U /opt/hostedtoolcache", want: "runner"},
		{name: "another missing tool cache of the pool", before: "echo RUNNER_TOOL_CACHE=/home/runner/a >/etc/environment", pool: map[string]string{"RUNNER_TOOL_CACHE": "/x/y"}, fails: cannotCreate},
		{name: "Gitea with variables and a missing tool cache of the pool", provider: config.ProviderGitea, before: itGitea, pool: map[string]string{"X": "2", "RUNNER_TOOL_CACHE": "/x/y"}, fails: cannotCreate},
		{name: "Gitea with variables of the pool", provider: config.ProviderGitea, before: itGitea, pool: map[string]string{"X": "2"}, report: itReport("runner", "/home/runner", "runner", "2")},
		{name: "folder that the user cannot enter", before: "mkdir -m 0766 /opt/hostedtoolcache; chown 1234 /opt/hostedtoolcache", fails: "runner cannot write to /opt/hostedtoolcache, which belongs to UNKNOWN (ID 1234). " + give},
		{name: "another tool cache", before: "mkdir -m 0755 /srv/other; chown 1234 /srv/other; ln -s /srv/other /opt/hostedtoolcache; mkdir /x; echo RUNNER_TOOL_CACHE=/x >/etc/environment", report: strings.Replace(works, "tool cache", "mkdir: cannot create directory '/opt/hostedtoolcache/tool': Permission denied", 1)},
		{name: "the same tool cache in the file", before: "mkdir -m 0755 /srv/other; chown 1234 /srv/other; ln -s /srv/other /opt/hostedtoolcache; echo RUNNER_TOOL_CACHE=/opt/hostedtoolcache/ >/etc/environment", fails: "runner cannot write to /opt/hostedtoolcache, a link to /srv/other, which"},
		{name: "another tool cache of the runner", before: "useradd -m -s /bin/bash -u 1001 runner; mkdir -m 0755 /srv/other; chown 1234 /srv/other; ln -s /srv/other /opt/hostedtoolcache; cp -a /srv/new /home/runner/actions-runner; mkdir /x; echo AGENT_TOOLSDIRECTORY=/x >/home/runner/actions-runner/.env", report: strings.Replace(works, "tool cache", "mkdir: cannot create directory '/opt/hostedtoolcache/tool': Permission denied", 1)},
		{name: "tool cache in the work directory", before: "useradd -m -s /bin/bash -u 1001 runner; mkdir -m 0755 /srv/other; chown 1234 /srv/other; ln -s /srv/other /opt/hostedtoolcache; cp -a /srv/new /home/runner/actions-runner; mkdir -p /home/runner/actions-runner/_work/_tool", report: strings.Replace(works, "tool cache", "mkdir: cannot create directory '/opt/hostedtoolcache/tool': Permission denied", 1)},
		{name: "arvm's tool cache in .env", before: other + inImage + "echo AGENT_TOOLSDIRECTORY=/opt/hostedtoolcache >.env", fails: otherCannot},
		{name: "arvm's tool cache in .env, with a Windows line ending", before: other + inImage + "printf 'X=1\nRUNNER_TOOL_CACHE=/opt/hostedtoolcache/\r\n' >.env", fails: otherCannot},
		{name: "arvm's tool cache in .env, without a line ending", before: other + inImage + "printf RUNNER_TOOLSDIRECTORY=/opt/hostedtoolcache >.env", fails: otherCannot},
		{name: "arvm's tool cache in .env, another one in the file", before: other + inImage + "echo RUNNER_TOOL_CACHE=/x >/etc/environment; echo RUNNER_TOOL_CACHE=/opt/hostedtoolcache >.env", fails: otherCannot},
		{name: "another tool cache in .env, arvm's in the file", before: other + inImage + "mkdir /x; echo RUNNER_TOOL_CACHE=/opt/hostedtoolcache >/etc/environment; printf 'RUNNER_TOOL_CACHE=/opt/hostedtoolcache\nRUNNER_TOOL_CACHE=/x\n' >.env", report: noToolCache},
		{name: "empty tool cache in .env", before: other + inImage + "echo RUNNER_TOOL_CACHE= >.env", report: noToolCache},
		{name: "missing tool cache in .env", before: inImage + "echo RUNNER_TOOL_CACHE=/opt/hostedtoolcache >.env", check: "stat -c %U /opt/hostedtoolcache", want: "runner"},
		{name: "missing tool cache in the file", before: "echo RUNNER_TOOLSDIRECTORY=/opt/hostedtoolcache/ >/etc/environment", check: "stat -c %U /opt/hostedtoolcache", want: "runner"},
		{name: "missing tool cache of the instance", env: []string{"AGENT_TOOLSDIRECTORY=/opt/hostedtoolcache"}, check: "stat -c %U /opt/hostedtoolcache", want: "runner"},
		{name: "link to nothing instead of the chosen tool cache", before: "ln -s /srv/none /opt/hostedtoolcache; echo RUNNER_TOOL_CACHE=/opt/hostedtoolcache >/etc/environment", fails: "runner cannot create the tool cache /opt/hostedtoolcache: "},
		{name: "another missing tool cache in the home", before: inImage + "echo RUNNER_TOOL_CACHE=/home/runner/a/b >.env", report: noTools, check: "stat -c %U /home/runner/a /home/runner/a/b", want: "runner\nrunner"},
		{name: "another missing tool cache in .env", before: inImage + "echo RUNNER_TOOLSDIRECTORY=/x/y >.env", fails: cannotCreate},
		{name: "another missing tool cache in the file", before: "echo RUNNER_TOOL_CACHE=/x/y >/etc/environment", fails: cannotCreate},
		{name: "Gitea with a missing tool cache", provider: config.ProviderGitea, before: itGitea + "; echo RUNNER_TOOL_CACHE=/opt/hostedtoolcache >/etc/environment", check: "stat -c %U /opt/hostedtoolcache", want: "runner"},
		{name: "Gitea with another missing tool cache", provider: config.ProviderGitea, before: itGitea + "; echo RUNNER_TOOL_CACHE=/x/y >/etc/environment", fails: cannotCreate},
		{name: "old folders in the runner directory", before: inImage + "mkdir -m 0755 _diag _work", check: "stat -c %U /home/runner/actions-runner/_diag /home/runner/actions-runner/_work", want: "runner\nrunner"},
		{name: "old _work in the target of the runner directory", before: linked + "mkdir -m 0755 _work; sleep 0.1", fails: "runner cannot write to /home/runner/actions-runner/_work, which belongs to root (ID 0). " + give},
		{name: "old _diag that arvm changes", before: linked + "mkdir -m 0755 _diag; sleep 0.1", check: "stat -c %U /srv/target/_diag", want: "runner"},
		{name: "old _diag that stays the same", before: linked + "mkdir -m 0755 _diag; touch _diag/version.log; sleep 0.1", fails: "runner cannot write to /home/runner/actions-runner/_diag, which belongs to root (ID 0). " + give},
		{name: "link instead of _work", before: inImage + "mkdir -m 0755 /srv/work; ln -s /srv/work _work", fails: "runner cannot write to /home/runner/actions-runner/_work, a link to /srv/work, which belongs to root (ID 0). " + give},
		{name: "image with a USER line and nested", nested: true, container: []string{"--user", "ubuntu"}, fails: "docker install script failed with exit code 1: commands in the instance run as ubuntu and not as root"},
		{
			name:   "files in the target of the runner directory",
			before: "useradd -m -s /bin/bash -u 1001 runner; mkdir -m 0755 /srv/target; ln -s /srv/target /home/runner/actions-runner; cd /srv/target; chown runner: .; touch /srv/hard old; ln /srv/hard hard; ln -s /etc soft; mkdir -p dir; touch dir/old; sleep 0.1",
			setup:  "#!/bin/bash\nln -s /etc/passwd /srv/target/new-link\n",
			check:  "cd /srv/target; stat -c '%n %U' /srv/hard old soft dir/old /etc /etc/passwd new-link bin/Runner.Listener _diag",
			want:   "/srv/hard root\nold root\nsoft root\ndir/old root\n/etc root\n/etc/passwd root\nnew-link runner\nbin/Runner.Listener runner\n_diag runner",
		},
		{name: "home of another ID", before: "useradd -s /bin/bash -u 1001 runner; mkdir -m 0755 /home/runner; chown 1234 /home/runner", fails: "runner cannot write to /home/runner, which belongs to UNKNOWN (ID 1234). " + give},
		{name: "closed home of another ID", before: "useradd -s /bin/bash -u 1001 runner; mkdir -m 0750 /home/runner; chown 1234 /home/runner", fails: "runner cannot write to /home/runner, which belongs to UNKNOWN (ID 1234). " + give},
		{name: "link instead of the home", before: "useradd -s /bin/bash -u 1001 runner; mkdir -m 0755 /srv/target; ln -s /srv/target /home/runner", fails: "runner cannot write to /home/runner, a link to /srv/target, which belongs to root (ID 0). " + give},
		{name: "link instead of the home, to a directory of the user", before: "useradd -s /bin/bash -u 1001 runner; mkdir -m 0755 /srv/target; ln -s /srv/target /home/runner; chown runner:runner /srv/target", check: "ls -d /srv/target/actions-runner", want: "/srv/target/actions-runner"},
		{name: "link instead of the runner directory", before: "useradd -m -s /bin/bash -u 1001 runner; mkdir -m 0755 /srv/target; ln -s /srv/target /home/runner/actions-runner", fails: "runner cannot write to /home/runner/actions-runner, a link to /srv/target, which belongs to root (ID 0). " + give},
		{name: "link instead of the runner directory, to a directory of the user", before: "useradd -m -s /bin/bash -u 1001 runner; mkdir -m 0755 /srv/target; ln -s /srv/target /home/runner/actions-runner; chown runner:runner /srv/target", check: "ls -d /srv/target/run.sh", want: "/srv/target/run.sh"},
		{name: "link instead of the tool cache", before: "useradd -m -s /bin/bash -u 1001 runner; mkdir -m 0755 /srv/target; ln -s /srv/target /opt/hostedtoolcache", fails: "runner cannot write to /opt/hostedtoolcache, a link to /srv/target, which belongs to root (ID 0). " + give},
		{name: "link instead of the tool cache, to a directory of the user", before: "useradd -m -s /bin/bash -u 1001 runner; mkdir -m 0755 /srv/target; ln -s /srv/target /opt/hostedtoolcache; chown runner:runner /srv/target", check: "ls -d /srv/target/tool", want: "/srv/target/tool"},
		{name: "image with a USER line", container: []string{"--user", "ubuntu"}, fails: "commands in the instance run as ubuntu and not as root. Remove the USER line of its image"},
		{name: "credentials in an open home", before: itOpenHome + "touch .credentials_rsaparams; chmod 0644 .credentials_rsaparams", check: itReadKey, want: "600 runner\nhas access\nkey\n0"},
		{name: "link instead of the credentials", before: itOpenHome + "ln -s /srv/target .credentials_rsaparams", check: itReadKey, want: "600 runner\nhas access\nkey\n0"},
		// As before there was a choice, also with a user that others could not use
		{name: "root", user: config.RootUser, before: "useradd -m -u 999 runner", env: []string{"XDG_RUNTIME_DIR=/run/user/0"},
			report: "root\nroot\n/root   /bin/bash\nsession=/run/user/0,\nroot=1 X= jit=jitsecret\n0\nrunner directory\ntool cache\nhome\ncredentials\n0",
			check:  "stat -c %U /home/runner /home/runner/actions-runner/bin/Runner.Listener; ls /etc/sudoers.d", want: "runner\nroot\nREADME"},
		{name: "session of root", env: []string{"XDG_RUNTIME_DIR=/run/user/0", "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/0/bus"}},
		{name: "session of root, only the directory", env: []string{"XDG_RUNTIME_DIR=/run/user/0/", "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/0/bus,guid=1"}},
		{name: "similar session", env: []string{"XDG_RUNTIME_DIR=/run/user/01000", "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/01000/bus"},
			report: strings.Replace(works, "session=,", "session=/run/user/01000,unix:path=/run/user/01000/bus", 1)},
		{name: "session in the file", env: []string{"XDG_RUNTIME_DIR=/run/user/0", "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/0/bus"},
			before: "printf 'XDG_RUNTIME_DIR=/run/user/0\\nDBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/0/x\\n' >/etc/environment",
			report: strings.Replace(works, "session=,", "session=/run/user/0,unix:path=/run/user/0/x", 1)},
		{name: "Gitea with a session of root", provider: config.ProviderGitea, env: []string{"XDG_RUNTIME_DIR=/run/user/0", "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/0/bus"}, before: itGitea},
		// Only GitHub's runner uses these
		{name: "Gitea with the files of GitHub's runner", provider: config.ProviderGitea, before: itGitea + "; mkdir -p _work/_tool; echo RUNNER_TOOL_CACHE=/x >.env", check: "stat -c %U /opt/hostedtoolcache/tool", want: "runner"},
		{name: "Gitea with the files of GitHub's runner and a tool cache of another user", provider: config.ProviderGitea, before: other + itGitea + "; mkdir -p _work/_tool; echo RUNNER_TOOL_CACHE=/x >.env", fails: otherCannot},
		{name: "Gitea with a _work of another user", provider: config.ProviderGitea, before: "useradd -m -s /bin/bash -u 1001 runner; " + itGitea + "; mkdir -m 0755 /srv/work; ln -s /srv/work _work",
			report: strings.Replace(works, "runner directory", "touch: cannot touch '_work/a': Permission denied", 1)},
		{name: "Gitea", provider: config.ProviderGitea, before: itGitea, check: "cd /home/runner/gitea-runner; stat -c '%U %a' .runner; stat -c %U arvm.yaml gitea-runner", want: "runner 600\nrunner\nrunner"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := itContainer{name: "arvm-it-user-" + strings.ToLower(rand.Text()[:8])}
			args := []string{"run", "--rm", "-d", "--name", c.name}
			if tc.network != "" {
				args = append(args, "--network", tc.network)
			}
			for _, variable := range tc.env {
				args = append(args, "-e", variable)
			}
			args = append(args, tc.container...)
			from := tc.image
			if from == "" {
				from = image
			}
			if output, err := exec.CommandContext(t.Context(), "docker", append(args, from, "sleep", "600")...).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, output)
			}
			t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", c.name).Run() })
			c.sh(t, itPrepare+tc.before)
			before := c.sh(t, owned)

			cfg := config.InstanceConfig{User: tc.user, Nested: tc.nested, Env: tc.pool}
			if cfg.User == "" {
				cfg.User = config.DefaultUser
			}
			if tc.setup != "" {
				cfg.SetupScript = setupFile(t, tc.setup)
			}
			if tc.hook != "" {
				cfg.JobStartedHook = setupFile(t, tc.hook)
			}
			tt := newTracked(t)
			tt.m.log = logging.New("error")
			tt.m.runnerVersion, tt.m.giteaRunnerVersion = "9.9.9", "9.9.9"
			sw := tt.m.software(tc.provider)
			err := tt.m.prepareInstance(t.Context(), c, c.name, "r1", sw, cfg, func(err error) error { return err })
			if tc.fails != "" {
				// The list of processes can have the expected text too, in the source of a script
				if err == nil || errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), tc.fails) {
					t.Fatalf("Expected the error %q, got %v", tc.fails, err)
				}
				if strings.HasPrefix(tc.fails, "cannot run jobs") && c.sh(t, owned) != before {
					t.Error("Expected no file to have another owner")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := tt.m.copyJobHooks(t.Context(), c, c.name, cfg); err != nil {
				t.Fatal(err)
			}
			info := ""
			if tc.provider != config.ProviderGitea {
				info = "details"
			}
			if err := tt.m.startRunner(t.Context(), c, c.name, sw, "jitsecret", jobVariables(cfg), startArgs(info, cfg.User, "", c.Type())...); err != nil {
				t.Fatal(err)
			}
			end := time.Now().Add(20 * time.Second)
			for c.sh(t, "[ ! -e /tmp/report ] || echo done") == "" {
				if time.Now().After(end) {
					t.Fatalf("The runner did not run: %s", c.sh(t, "cat /var/log/arvm-runner.log"))
				}
				time.Sleep(200 * time.Millisecond)
			}
			want := tc.report
			if want == "" {
				want = works
			}
			if got := c.sh(t, "cat /tmp/report"); got != want {
				t.Errorf("Expected the report\n%s\ngot\n%s", want, got)
			}
			if tc.check != "" {
				if got := c.sh(t, tc.check); got != tc.want {
					t.Errorf("Expected\n%s\ngot\n%s", tc.want, got)
				}
			}
		})
	}
}

// The start scripts measure what a job uses until the runner has ended. The container has
// no init, so the runner stays as a zombie.
func TestIntegration_Usage(t *testing.T) {
	image := os.Getenv("ARVM_IT_USER_IMAGE")
	if image == "" {
		t.Skip("ARVM_IT_USER_IMAGE is not set")
	}
	const loop = `for p in $(grep -lza '^arvm-usage$' /proc/[0-9]*/cmdline 2>/dev/null); do p=${p%/cmdline}; [ "$p" = "/proc/$$" ] || echo "$p"; done`
	for _, provider := range providers {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			c := itContainer{name: "arvm-it-usage-" + strings.ToLower(rand.Text()[:8])}
			if output, err := exec.CommandContext(t.Context(), "docker", "run", "-d", "--name", c.name, "--entrypoint", "sleep", image, "600").CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, output)
			}
			t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", c.name).Run() })
			tt := newTracked(t)
			sw := tt.m.software(provider)
			c.sh(t, `id runner >/dev/null 2>&1 || useradd -m -s /bin/bash runner
mkdir -p ~runner/`+sw.dir+`/bin && cd ~runner/`+sw.dir+` && cp /bin/bash bin/Runner.Worker
printf '#!/bin/bash\nwhile [ ! -e /tmp/work ]; do sleep 0.1; done\nbin/Runner.Worker -c "while [ ! -e /tmp/end ]; do :; done"\n' >run.sh
chmod 0755 run.sh && cp run.sh gitea-runner && chown -R runner: .`)
			const variables = "PATH=/pool/bin\nLD_PRELOAD=/pool/lib.so\nPOOL_VARIABLE=x\n"
			if err := tt.m.startRunner(t.Context(), c, c.name, sw, "jitsecret", variables, startArgs("", "runner", "", c.Type())...); err != nil {
				t.Fatal(err)
			}
			wait := func(what, script string) {
				t.Helper()
				for end := time.Now().Add(time.Minute); c.sh(t, script) == ""; time.Sleep(500 * time.Millisecond) {
					if time.Now().After(end) {
						t.Fatalf("Expected %s, got %q", what, c.sh(t, "cat "+jobusage.Path+"; ps aux"))
					}
				}
			}
			wait("numbers", "cat "+jobusage.Path+" || true")
			if got := c.sh(t, `for p in $(`+loop+`); do stat -c %U "$p"; tr '\0' ' ' <"$p/environ"; echo; done | sort -u`); strings.Contains(got, "jitsecret") || !strings.Contains(got, "root") || strings.Contains(got, "runner") || strings.Contains(strings.ToLower(got), "pool") || strings.Contains(got, "LD_") {
				t.Error("Expected a process of root without the variables of the runner and the pool")
			}
			// It waits for the process of the runner. Root in a container cannot read the
			// variables of other users
			if got := c.sh(t, `for p in $(`+loop+`); do r=$(tr '\0' '\n' <"$p/cmdline" | tail -n 2 | grep -x '[0-9][0-9]*'); stat -c %U "/proc/$r"; tr '\0' ' ' <"/proc/$r/cmdline"; setpriv --reuid runner --regid runner --init-groups cat "/proc/$r/environ" | tr '\0' '\n' | grep -x 'POOL_VARIABLE=.*'; done`); !strings.HasPrefix(got, "runner\n") || !strings.Contains(got, "run") || !strings.HasSuffix(got, "POOL_VARIABLE=x") {
				t.Errorf("Expected the process of the runner with the variables of the pool, got %q", got)
			}
			if got := c.sh(t, "stat -c '%a %U' "+jobusage.Path+" /run/arvm"); got != "600 root\n700 root" {
				t.Errorf("Expected that only root can use the file, got %q", got)
			}
			before := jobusage.Parse(c.sh(t, "cat "+jobusage.Path))
			if before.CPU.Valid != (provider == config.ProviderGitea) {
				t.Errorf("Unexpected CPU time before the job: %+v", before)
			}
			c.sh(t, "touch /tmp/work")
			time.Sleep(12 * time.Second)
			c.sh(t, "touch /tmp/end")
			wait("the end of the script", `[ -n "$(`+loop+`)" ] || echo ended`)
			got := jobusage.Parse(c.sh(t, "cat "+jobusage.Path))
			if got.CPU.Int64 < 4e6 || got.CPU.Int64 > 30e6 || got.Memory.Int64 < 1<<20 || got.Memory.Int64 > 100<<20 || got.Disk.Valid {
				t.Errorf("Unexpected numbers: %+v", got)
			}
		})
	}
}
