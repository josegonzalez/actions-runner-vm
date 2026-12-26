package runner

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// findUserScript is a part of other scripts. Its function find_user sets variables to
// what the instance knows about a user, and fails if there is none. ARVM_RUN is a command
// that runs others as that user, with all of its groups.
const findUserScript = `find_user() {
  local ENTRY
  ENTRY="$(getent passwd "$1")" || return 1
  ARVM_USER="$1"
  IFS=: read -r _ _ ARVM_UID ARVM_GID _ ARVM_HOME ARVM_SHELL <<<"$ENTRY"
  ARVM_HOME="${ARVM_HOME%/}"
  ARVM_OWNER="$ARVM_UID:$ARVM_GID"
  ARVM_RUN=(setpriv "--reuid=$ARVM_UID" "--regid=$ARVM_GID" --init-groups)
}
`

// installDirScript is a part of the install scripts, whose third argument is the user.
const installDirScript = `if [ -n "$3" ]; then
  find_user "$3"
  cd "$ARVM_HOME"
else
  cd /home/runner 2>/dev/null || cd /root
fi
`

// startUserScript is a part of the start scripts, whose second argument is the user. The
// instance can have variables with these names. They are empty for root. Orbstack starts
// commands in a session of root, whose sockets no other user can open, so the variables
// that point to them are removed. The rest of the environment stays.
const startUserScript = findUserScript + `ARVM_USER=
ARVM_RUN=()
if [ -n "$2" ]; then
  find_user "$2"
  case "$XDG_RUNTIME_DIR/" in /run/user/0/*) unset XDG_RUNTIME_DIR ;; esac
  case "$DBUS_SESSION_BUS_ADDRESS" in *=/run/user/0 | *=/run/user/0[/,\;]*) unset DBUS_SESSION_BUS_ADDRESS ;; esac
fi
`

// requireRootScript is a part of the scripts that run first in an instance.
const requireRootScript = `require_root() {
  [ "$(id -u)" != 0 ] || return 0
  echo "commands in the instance run as $(id -un) and not as root. Remove the USER line of its image" >&2
  exit 1
}
`

// userScript prepares the user that runs jobs, which is its first argument, after Docker
// is installed. It changes nothing for a user that the image needs itself. If the second
// argument is "nested", jobs must be able to use Docker. Only the reason of an error is on
// stderr.
const userScript = `#!/bin/bash
set -e
export LC_ALL=C DEBIAN_FRONTEND=noninteractive
` + findUserScript + requireRootScript + `
require_root
if ! find_user "$1"; then
  NEXT=1001
  while getent passwd "$NEXT" >/dev/null; do NEXT=$((NEXT + 1)); done
  GROUP=(--user-group)
  if getent group "$1" >/dev/null; then GROUP=(--gid "$1"); fi
  if ! OUTPUT="$(useradd --create-home --home-dir "/home/$1" --shell /bin/bash --uid "$NEXT" "${GROUP[@]}" "$1" 2>&1)"; then
    echo "could not create the user $1: $OUTPUT" >&2
    exit 1
  fi
  find_user "$1"
fi
if [ "$ARVM_UID" -lt 1000 ] || ! [[ "$ARVM_HOME" =~ ^/home/[^/.][^/]*$ ]]; then
  echo "cannot run jobs as $1 (ID $ARVM_UID, home $ARVM_HOME): the ID must be at least 1000 and the home directly below /home. Change the user in the image, or set instance.user to root" >&2
  exit 1
fi
# useradd without --create-home only writes down where it would be
if [ ! -d "$ARVM_HOME" ]; then
  mkdir -p "$ARVM_HOME"
  chown "$ARVM_OWNER" "$ARVM_HOME"
fi

install_packages() {
  if command -v apt-get >/dev/null 2>&1; then
    apt-get update && apt-get install -y --no-install-recommends "$@"
  elif command -v dnf >/dev/null 2>&1; then
    dnf install -y "$@"
  else
    echo "the image has neither apt-get nor dnf"
    return 1
  fi
}
PACKAGES=()
command -v sudo >/dev/null 2>&1 || PACKAGES+=(sudo)
command -v setpriv >/dev/null 2>&1 || PACKAGES+=(util-linux)
if [ "${#PACKAGES[@]}" -gt 0 ]; then
  # Another process can use the package manager while a machine boots
  until OUTPUT="$(install_packages "${PACKAGES[@]}" 2>&1 </dev/null)"; do
    if [ "$SECONDS" -lt 300 ] &&
      grep -qiE '(unable to|could not get|acquire|obtain) (.* )?lock( |$)|locked by another process' <<<"$OUTPUT"; then
      sleep 5
      continue
    fi
    printf '%s\n' "$OUTPUT"
    echo "could not install sudo and util-linux. Add them to the image, or set instance.user to root" >&2
    exit 1
  done
  printf '%s\n' "$OUTPUT"
fi
mkdir -p /etc/sudoers.d
printf '%s ALL=(ALL) NOPASSWD:ALL\n' "$1" >/etc/sudoers.d/arvm
chmod 0440 /etc/sudoers.d/arvm

if getent group docker >/dev/null; then
  usermod -aG docker "$1"
elif [ "$2" = nested ] && command -v docker >/dev/null 2>&1; then
  echo "Docker is installed, but the group docker is missing. Add it to the image, or set instance.user to root" >&2
  exit 1
fi
`

// ownerScript gives the user that is its first argument the files that it needs, after
// everything else that prepares the instance. It neither follows links nor leaves the
// file system, and does not touch files that have the right owner, since that would copy
// them. Files of root in the home are from an image or a setup script. The second argument
// is the runner's directory in the home. A link in place of a directory can point to
// anything, so its target must already be the user's. In the target of the runner's
// directory, the user only gets what was written or changed since userScript wrote its file
// for sudo, by arvm, the setup script or anything else. The rest can belong to something
// else, so the script fails if the user cannot write to a directory that jobs need.
const ownerScript = `#!/bin/bash
set -e
` + findUserScript + `
find_user "$1"
` + environmentScript + ownToolCacheScript + `
# The setup script can have installed Docker
if getent group docker >/dev/null; then usermod -aG docker "$1"; fi
DIR="$ARVM_HOME/$2"
if [ ! -L "$DIR" ]; then
  find "$DIR" -xdev ! -uid "$ARVM_UID" -exec chown -h "$ARVM_OWNER" {} +
elif [ "$(stat -L -c %u "$DIR")" = "$ARVM_UID" ]; then
  find "$DIR/" -xdev ! -uid "$ARVM_UID" -cnewer /etc/sudoers.d/arvm -exec chown -h "$ARVM_OWNER" {} +
fi
for DIR in "$ARVM_HOME" /opt/hostedtoolcache; do
  [ ! -d "$DIR" ] || find "$DIR" -xdev -uid 0 -exec chown -h "$ARVM_OWNER" {} +
done
if ! OUTPUT="$("${ARVM_RUN[@]}" sudo -n true 2>&1 </dev/null)"; then
  echo "sudo does not work without a password for $1: $OUTPUT" >&2
  exit 1
fi
# Jobs can also use a tool cache in which they cannot write, if the image chooses it
CHECKED=("$ARVM_HOME" "$ARVM_HOME/$2")
cd "$ARVM_HOME/$2"
if [ "$2" = actions-runner ]; then
  CHECKED+=("$ARVM_HOME/$2/_diag" "$ARVM_HOME/$2/_work")
  # GitHub's runner replaces its variables with those in this file
  if [ -f .env ]; then
    while IFS= read -r LINE || [ -n "$LINE" ]; do
      LINE="${LINE%$'\r'}"
      case "$LINE" in RUNNER_TOOL_CACHE=* | RUNNER_TOOLSDIRECTORY=* | AGENT_TOOLSDIRECTORY=*) ARVM_VARIABLES+=("$LINE") ;; esac
    done <.env
    find_tool_cache
  fi
fi
case "${ARVM_TOOL_CACHE%/}" in
  /opt/hostedtoolcache)
    make_tool_cache || true # The error follows below
    CHECKED+=(/opt/hostedtoolcache)
    ;;
  "") [ "$2" = actions-runner ] && own_tool_cache || CHECKED+=(/opt/hostedtoolcache) ;;
esac
for DIR in "${CHECKED[@]}"; do
  if [ ! -d "$DIR" ] || "${ARVM_RUN[@]}" test -w "$DIR" -a -x "$DIR"; then continue; fi
  LINK=
  if [ -L "$DIR" ]; then LINK=", a link to $(readlink -f "$DIR")"; fi
  echo "$1 cannot write to $DIR$LINK, which belongs to $(stat -L -c '%U (ID %u)' "$DIR"). Give it to $1 in the image, or set instance.user to root" >&2
  exit 1
done
# The runners create the tool cache at the start of each job, which fails without it
if [ -n "$ARVM_TOOL_CACHE" ] && ! OUTPUT="$("${ARVM_RUN[@]}" mkdir -p -- "$ARVM_TOOL_CACHE" 2>&1)"; then
  echo "$1 cannot create the tool cache $ARVM_TOOL_CACHE: $OUTPUT. Create it in the image and give it to $1, or set instance.user to root" >&2
  exit 1
fi
`

// withUser returns the arguments of a script for its first optional one and the user that
// runs the jobs. The script gets no empty arguments at the end, and none for root.
func withUser(arg, user string) []string {
	switch {
	case user != config.RootUser:
		return []string{arg, user}
	case arg != "":
		return []string{arg}
	}
	return nil
}

// giveToUser gives a user the files that it needs to run jobs. It must follow
// everything that can create some, and precede the registration of a runner. variables are
// the lines of jobVariables, which can choose the tool cache.
func (m *Manager) giveToUser(ctx context.Context, b types.Backend, instanceID, user string, sw software, variables string, logOutput func(output string)) error {
	if user == config.RootUser {
		return nil
	}
	var stdin io.Reader
	if variables != "" {
		stdin = strings.NewReader(variables)
	}
	if err := m.runSetupWith(ctx, b, instanceID, "owner script", []string{"bash", "-c", ownerScript, "owner", user, sw.dir}, stdin, logOutput); err != nil {
		return fmt.Errorf("failed to prepare the user %s: %w", user, err)
	}
	return nil
}
