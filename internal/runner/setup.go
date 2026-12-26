package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"

	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// setupScript runs the script that it reads from stdin, as root and with an empty
// stdin. The first line of that script chooses its interpreter. It is in /root, since
// /tmp may not allow programs.
const setupScript = `#!/bin/bash
set -e
DIR="$(mktemp -d /root/arvm-setup.XXXXXX)"
trap 'rm -rf "$DIR"' EXIT
cat >"$DIR/setup"
chmod 0700 "$DIR/setup"
"$DIR/setup" </dev/null
`

// environmentScript is a part of the start scripts. It sets ARVM_VARIABLES to the
// variables that the runner gets from /etc/environment and from the lines of jobVariables,
// which it reads from stdin, and ARVM_TOOL_CACHE to the tool cache that these or the
// instance choose. It executes and expands nothing in either of them.
// It skips the names of the file that bash sets itself, as config.BashNames, since bash
// evaluates the values of some of them, and those that the runner reads as its arguments,
// whose case it ignores. Config refuses them for a pool. The
// variables of the user that runs the jobs come last, so that nothing replaces them.
// export_variables sets the variables of the shell itself, so that they are not in the
// arguments of a program, which every user of the host can see. They can have names that
// the scripts use, so only subshells may call it. The arrays would keep such a name from
// being exported.
// Directories in PATH are only added, since an image can have more than its file.
const environmentScript = `export_variables() {
  set -- "${ARVM_VARIABLES[@]}"
  unset ARVM_VARIABLES ARVM_RUN ARVM_CONFIG
  [ "$#" = 0 ] || export "$@" 2>/dev/null || true
}
find_tool_cache() {
  ARVM_TOOL_CACHE="$(export_variables; printf %s "${RUNNER_TOOL_CACHE:-${RUNNER_TOOLSDIRECTORY:-$AGENT_TOOLSDIRECTORY}}")"
}
reserved_name() {
  case "$1" in
    BASH_ENV) return 1 ;;
    _ | BASH | BASH_* | BASHOPTS | BASHPID | COMP_WORDBREAKS | DIRSTACK | EPOCHREALTIME | EPOCHSECONDS | EUID | FUNCNAME | \
      GROUPS | HISTCMD | IFS | LINENO | OLDPWD | OPTERR | OPTIND | PIPESTATUS | PPID | PWD | RANDOM | SECONDS | \
      SHELLOPTS | SHLVL | SRANDOM | UID) return 0 ;;
  esac
  local RESULT=1
  shopt -s nocasematch
  case "$1" in ACTIONS_RUNNER_INPUT_*) RESULT=0 ;; esac
  shopt -u nocasematch
  return "$RESULT"
}
read_environment() {
  local LINE NAME VALUE DIR FILE_PATH MISSING
  ARVM_VARIABLES=()
  if [ -f /etc/environment ] && [ -r /etc/environment ]; then
    while read -r LINE || [ -n "$LINE" ]; do
      LINE="${LINE%$'\r'}"
      [[ "$LINE" =~ ^(export[[:space:]]+)?([A-Za-z_][A-Za-z0-9_]*)=(.*)$ ]] || continue
      NAME="${BASH_REMATCH[2]}"
      VALUE="${BASH_REMATCH[3]}"
      case "$VALUE" in
        \"*\" | \'*\') VALUE="${VALUE:1:${#VALUE}-2}" ;;
      esac
      if reserved_name "$NAME"; then continue; fi
      case "$NAME" in
        PATH) FILE_PATH="$VALUE" ;;
        *) ARVM_VARIABLES+=("$NAME=$VALUE") ;;
      esac
    done </etc/environment
  fi
  while IFS= read -r LINE; do
    case "$LINE" in
      PATH=*) FILE_PATH="${LINE#PATH=}:$FILE_PATH" ;;
      *=*) ARVM_VARIABLES+=("$LINE") ;;
    esac
  done
  while [ -n "$FILE_PATH" ]; do
    DIR="${FILE_PATH%%:*}"
    FILE_PATH="${FILE_PATH#"$DIR"}"
    FILE_PATH="${FILE_PATH#:}"
    case "$DIR" in /*) ;; *) continue ;; esac
    case ":$PATH:$MISSING" in *":$DIR:"*) ;; *) MISSING+="$DIR:" ;; esac
  done
  if [ -n "$MISSING" ]; then ARVM_VARIABLES+=("PATH=$MISSING$PATH"); fi
  find_tool_cache
}
# The runner's user gets the tool cache if it does not exist yet
make_tool_cache() {
  [ ! -d /opt/hostedtoolcache ] || return 0
  mkdir -p /opt/hostedtoolcache 2>/dev/null || return 1
  [ -z "$ARVM_USER" ] || chown "$ARVM_OWNER" /opt/hostedtoolcache
}
read_environment
if [ -n "$ARVM_USER" ]; then
  ARVM_VARIABLES+=("HOME=$ARVM_HOME" "USER=$ARVM_USER" "LOGNAME=$ARVM_USER" "SHELL=${ARVM_SHELL:-/bin/sh}")
fi
`

// startProgramScript is a part of the start scripts. Its function start_program replaces
// the subshell that calls it with a program that runs as the user and in the background.
// Root must not look for programs in the PATH of the pool. Not every version of bash keeps
// ignoring the signals of a terminal for a program that a background subshell starts.
const startProgramScript = `start_program() {
  trap '' INT QUIT
  if [ "${#ARVM_RUN[@]}" -gt 0 ]; then ARVM_RUN[0]="$(type -P setpriv || echo setpriv)"; fi
  set -- "$(type -P nohup || echo nohup)" "${ARVM_RUN[@]}" "$@"
  export_variables
  exec "$@"
}
`

// cachedActionsScript is a part of GitHub's start script, whose third argument is the
// directory with the actions that arvm copied. It is only a default, so it comes before
// the variables that something else set.
const cachedActionsScript = `if [ -n "$3" ] && [ -z "${ACTIONS_RUNNER_ACTION_ARCHIVE_CACHE+x}" ]; then
  ARVM_VARIABLES=("ACTIONS_RUNNER_ACTION_ARCHIVE_CACHE=$3" "${ARVM_VARIABLES[@]}")
fi
`

// ownToolCacheScript is a part of other scripts, for GitHub's runner. Its function
// own_tool_cache reports whether the runner in the current directory chooses a tool cache
// itself.
const ownToolCacheScript = `own_tool_cache() {
  [ -e _work/_tool ] || grep -qE '^(RUNNER_TOOL_CACHE|RUNNER_TOOLSDIRECTORY|AGENT_TOOLSDIRECTORY)=' .env 2>/dev/null
}
`

// errBaseFilesChanged means that a base would have other contents than its hash says.
var errBaseFilesChanged = errors.New("the user data or the setup script changed while the base was built")

// maxSetupScript limits the size of a script of a pool.
const maxSetupScript = 1 << 20

// openRegular opens a file, but nothing else, such as a pipe, which would wait for a
// writer. flags are added to those that it needs.
func openRegular(path string, flags ...int) (*os.File, error) {
	all := os.O_RDONLY | syscall.O_NONBLOCK
	for _, flag := range flags {
		all |= flag
	}
	file, err := os.OpenFile(path, all, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", path)
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// CheckUserData returns an error if a pool's user data file cannot be read. An empty
// path is fine.
func CheckUserData(path string) error {
	if path == "" {
		return nil
	}
	file, err := openRegular(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	_, err = io.Copy(io.Discard, file)
	return err
}

// readScript returns the contents of a script of a pool.
func readScript(path string) ([]byte, error) {
	file, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	script, err := io.ReadAll(io.LimitReader(file, maxSetupScript+1))
	if err != nil {
		return nil, err
	}
	if len(script) > maxSetupScript {
		return nil, fmt.Errorf("%s is larger than 1 MiB", path)
	}
	return script, nil
}

// ReadSetupScript returns the contents of a pool's setup script, which must have a line
// with its interpreter. They are nil if path is empty.
func ReadSetupScript(path string) ([]byte, error) {
	if path == "" {
		return nil, nil
	}
	script, err := readScript(path)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(script, []byte("#!")) {
		return nil, fmt.Errorf("%s must start with #! and an interpreter, such as #!/bin/bash", path)
	}
	if line, _, _ := bytes.Cut(script, []byte("\n")); bytes.HasSuffix(line, []byte("\r")) {
		return nil, fmt.Errorf("%s has Windows line endings (CRLF), so its interpreter would not be found. Save it with Unix line endings (LF)", path)
	}
	return script, nil
}

// runSetupScript runs the contents of a pool's setup script in an instance that has
// everything else that its runner needs.
func (m *Manager) runSetupScript(ctx context.Context, b types.Backend, instanceID string, script []byte, logOutput func(output string)) error {
	limited, cancel := context.WithTimeout(ctx, m.limits.setup)
	defer cancel()
	result, err := b.Exec(limited, instanceID, []string{"bash", "-c", setupScript}, bytes.NewReader(script))
	if err != nil {
		// The output until then can say what took so long
		output := ""
		if result != nil {
			output = strings.TrimSpace(joinOutput(result.Stdout, result.Stderr))
		}
		if output != "" {
			output = ", output: " + output
		}
		if ctx.Err() == nil && errors.Is(limited.Err(), context.DeadlineExceeded) {
			return types.TimeLimit(fmt.Errorf("setup script took longer than %s%s", m.limits.setup, output))
		}
		if output != "" {
			// limitError would replace the output together with the error that it wraps
			return fmt.Errorf("setup script failed: %v%s", err, output)
		}
		return fmt.Errorf("setup script failed: %w", err)
	}
	if result.ExitCode != 0 {
		// Many programs print their errors to stdout
		reason := result.Stderr
		if strings.TrimSpace(reason) == "" {
			reason = result.Stdout
		} else {
			logOutput(result.Stdout)
		}
		return fmt.Errorf("setup script failed with exit code %d: %s", result.ExitCode, reason)
	}
	logOutput(joinOutput(result.Stdout, result.Stderr))
	return nil
}
