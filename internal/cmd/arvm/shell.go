package arvm

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"regexp"
	"strconv"
	"syscall"

	"github.com/josegonzalez/actions-runner-vm/internal/backend"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/shell"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/spf13/cobra"
)

var shellCmd = &cobra.Command{
	Use:   "shell <runner> [-- <command> [arguments]]",
	Short: "Open a shell in the machine of a runner",
	Long: `Open a shell as root in the machine of a runner, given by its ID or name, with
the tool that its backend uses. After --, a command runs instead of a shell, and
its exit code is that of arvm.

The server may be running. Run the command as the user that runs the server, or
as another one that can use its configuration, its database and the backend. It
records in the database that a shell was opened, but not what happens in it.`,
	Example: `  arvm shell arvm-linux-x64-1a2b3c4d
  arvm shell arvm-linux-x64-1a2b3c4d -- su - runner
  arvm shell arvm-linux-x64-1a2b3c4d -- cat /etc/os-release`,
	Args: func(cmd *cobra.Command, args []string) error {
		if dash := cmd.ArgsLenAtDash(); len(args) == 0 || dash == 0 {
			return errors.New("the ID or name of a runner is missing")
		} else if len(args) > 1 && dash != 1 {
			return errors.New("a command must follow --, as in: arvm shell <runner> -- ls -l")
		}
		return nil
	},
	RunE: runShell,
}

var shellPrint bool

func init() {
	rootCmd.AddCommand(shellCmd)
	shellCmd.Flags().BoolVar(&shellPrint, "print", false, "print the command for a shell instead of running it")
}

// shellStates are the states in which a runner's machine can be used.
var shellStates = map[runner.State]bool{
	runner.StateProvisioning: true,
	runner.StateRegistering:  true,
	runner.StateIdle:         true,
	runner.StateBusy:         true,
	runner.StateKept:         true,
	runner.StateFailed:       true,
}

// replaceProcess runs a program instead of arvm, which gets the terminal, the signals and
// the exit code that way. It only returns if that fails. Tests replace it.
var replaceProcess = syscall.Exec

func runShell(cmd *cobra.Command, args []string) error {
	cfg, _, err := loadConfig(cmd)
	if err != nil {
		return err
	}
	cmd.SilenceUsage = true // The errors from here on are not about how the command is used

	command, terminal := args[1:], hasTerminal()
	if len(command) == 0 {
		command = shell.Open
		// Who prints the command for a shell opens that later, with a terminal
		terminal = terminal || shellPrint
	}
	words, err := prepareShell(cfg, args[0], command, terminal, cmd.ErrOrStderr())
	if err != nil {
		return err
	}
	if shellPrint {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), shell.Join(words...))
		return err
	}
	// It was found before
	path, err := exec.LookPath(words[0])
	if err != nil {
		return err
	}
	return fmt.Errorf("failed to run %s: %w", path, replaceProcess(path, words, toolEnvironment(words[0], os.Environ())))
}

// orbVariables are all that orb gets from the environment. It passes some variables on to
// the machine, such as the address of a proxy, which can have a password.
var orbVariables = regexp.MustCompile(`^(?:PATH|HOME|USER|LOGNAME|TMPDIR|TERM|COLORTERM|LANG|LC_[A-Z]+)=`)

// toolEnvironment returns the variables for the tool of a backend. The other tools pass
// on none but TERM, and need some, such as DOCKER_HOST.
func toolEnvironment(tool string, environment []string) []string {
	if tool != "orb" {
		return environment
	}
	var kept []string
	for _, variable := range environment {
		if orbVariables.MatchString(variable) {
			kept = append(kept, variable)
		}
	}
	return kept
}

// prepareShell returns the command that runs another one in the machine of a runner, after
// it has recorded that. The database is closed then, since a shell can stay open for hours.
func prepareShell(cfg *config.Config, name string, command []string, terminal bool, warnings io.Writer) (words []string, err error) {
	path := cfg.Database.Path
	// Without this, a new and empty database would be created
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("failed to open %s: %w", path, err)
	}
	files, err := databaseOwnership.prepare(path)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, files.finish()) }()
	s, err := store.NewUnlocked(path)
	if err != nil {
		return nil, fmt.Errorf("failed to open %s: %w", path, err)
	}
	defer func() { err = errors.Join(err, s.Close()) }()

	r, err := findRunner(s, name)
	if err != nil {
		return nil, err
	}
	if words, err = backendCommand(cfg, r, command, terminal); err != nil || shellPrint {
		return words, err
	}
	// Nothing is recorded if the tool cannot be started
	if _, err := exec.LookPath(words[0]); err != nil {
		return nil, fmt.Errorf("the backend %s needs %s: %w", cleanText(r.BackendType), words[0], err)
	}
	if err := recordShell(s, r); err != nil {
		return nil, fmt.Errorf("nothing was started, since it could not be recorded: %w", err)
	}
	if r.State == string(runner.StateBusy) {
		_, _ = fmt.Fprintln(warnings, "A job is running on this runner. What you change can affect it, and the machine is deleted when the job ends.")
	}
	return words, nil
}

// findRunner returns the runner with an ID or name, if its machine can be used.
func findRunner(s *store.Store, name string) (*store.Runner, error) {
	r, err := s.GetRunner(name)
	if err == nil && r == nil {
		r, err = s.GetRunnerByName(name)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to load the runner: %w", err)
	}
	if r == nil {
		return nil, fmt.Errorf("%w: %s", runner.ErrNotFound, cleanText(name))
	}
	if !shellStates[runner.State(r.State)] {
		return nil, fmt.Errorf("the runner %s is %s, so its machine cannot be used", cleanText(r.Name), cleanText(r.State))
	}
	if r.InstanceID.String == "" {
		return nil, fmt.Errorf("the runner %s is %s and has no machine", cleanText(r.Name), cleanText(r.State))
	}
	return r, nil
}

// backendCommand returns the command of a runner's backend that runs another one in its
// machine. The backend is not initialized, since that can change the host.
func backendCommand(cfg *config.Config, r *store.Runner, command []string, terminal bool) ([]string, error) {
	for _, c := range cfg.Backends {
		if c.Name != r.BackendType {
			continue
		}
		backends, err := backend.NewCoordinator([]config.BackendConfig{c}, metrics.New(), logging.NewWithOutput("error", io.Discard))
		if err != nil {
			return nil, err
		}
		b, err := backends.Configured(c.Name)
		if err != nil {
			return nil, err
		}
		return b.Command(r.InstanceID.String, command, terminal)
	}
	return nil, fmt.Errorf("the backend %s of the runner is not in the configuration", cleanText(r.BackendType))
}

// recordShell stores who started something in the machine of a runner. Neither has the
// command, which can have secrets, and the entry in the logs, which everyone who can read
// the API sees, has no name.
func recordShell(s *store.Store, r *store.Runner) error {
	name := "UID " + strconv.Itoa(os.Getuid())
	if u, err := currentUser(); err == nil {
		name = u.Username
	}
	data := map[string]any{"pool": r.PoolID, "user": name}
	if r.CurrentJobID.Valid {
		data["job_id"] = r.CurrentJobID.Int64
	}
	// The caller can set it to anything, so it is only a hint
	if caller := os.Getenv("SUDO_USER"); caller != "" {
		data["sudo_user"] = caller
	}
	text, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if err := s.AddEvent("shell_opened", "runner", r.ID, string(text), name); err != nil {
		return err
	}
	return s.AddRunnerLog(r.ID, store.LogLevelShell, "A shell or command was started with arvm shell\n", 0)
}

// currentUser is replaced in tests.
var currentUser = user.Current
