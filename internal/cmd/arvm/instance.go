package arvm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/josegonzalez/actions-runner-vm/internal/backend"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
	"github.com/spf13/cobra"
)

var instanceCmd = &cobra.Command{
	Use:   "instance",
	Short: "Manage the instances of runners",
	Long:  `Commands for managing the instances that arvm created on its backends.`,
}

var instancePruneCmd = &cobra.Command{
	Use:   "prune [name...]",
	Short: "Delete leftover instances",
	Long: `List the instances on the backends of the configuration that look like those of a
runner, but that no runner in the database has. After a question, delete those that
this server created.

With names, delete only these. That also works for instances without a mark, whose
creator is unknown. arvm never deletes instances of another server, copies, or those
with an unknown mark. Use the tool of their backend for them.

The server can be running. Jobs that still run on a deleted instance fail.`,
	RunE: runInstancePrune,
}

var instancePruneYes bool

func init() {
	rootCmd.AddCommand(instanceCmd)
	instanceCmd.AddCommand(instancePruneCmd)

	instancePruneCmd.Flags().BoolVarP(&instancePruneYes, "yes", "y", false, "delete without a question, only with names")
}

// Tests replace them
var (
	hostname         = os.Hostname
	instanceBackends = configuredBackends
)

func runInstancePrune(cmd *cobra.Command, args []string) error {
	if instancePruneYes && len(args) == 0 {
		return errors.New("--yes needs the names of the instances to delete")
	}
	cfg, _, err := loadConfig(cmd)
	if err != nil {
		return err
	}
	// The errors from here on are not about how the command is used
	cmd.SilenceUsage = true
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}
	p := instancePruner{
		prompt: prompt{in: cmd.InOrStdin(), out: cmd.OutOrStdout(), terminal: hasTerminal(), yes: instancePruneYes},
		path:   cfg.Database.Path,
		failed: make(map[string]bool),
	}
	if err := p.run(context.Background(), cfg, args); err != nil {
		return errors.New(printable(err.Error()))
	}
	return nil
}

// configuredBackends returns the backends without initializing them, since that can change
// the host.
func configuredBackends(cfg *config.Config) (map[string]types.Backend, error) {
	coordinator, err := backend.NewCoordinator(cfg.Backends, metrics.New(), logging.NewWithOutput("error", io.Discard))
	if err != nil {
		return nil, err
	}
	backends := make(map[string]types.Backend)
	for _, name := range coordinator.List() {
		if backends[name], err = coordinator.Configured(name); err != nil {
			return nil, err
		}
	}
	return backends, nil
}

// openExisting opens the database at path for a command that must not create it, since it
// could belong to the wrong user. The returned function closes it.
func openExisting(path string) (*store.Store, func() error, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, nil, fmt.Errorf("failed to open %s: %w", path, err)
	}
	// Opening it can still create -wal and -shm files.
	files, err := databaseOwnership.prepare(path)
	if err != nil {
		return nil, nil, err
	}
	s, err := store.NewUnlocked(path)
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("failed to open %s: %w", path, err), files.finish())
	}
	return s, func() error { return errors.Join(s.Close(), files.finish()) }, nil
}

// readServerID returns the ID of the server that uses the database at path, or nothing if
// it has none or the database is a copy.
func readServerID(s *store.Store, path string) (string, error) {
	host, err := hostname()
	if err != nil {
		return "", nil
	}
	file, err := store.DatabaseFile(path, nil)
	if err != nil {
		return "", nil
	}
	return s.ServerID(host, file)
}

// instancePruner deletes leftover instances. What it prints about them comes from the
// backends, so it goes through printable.
type instancePruner struct {
	prompt
	path   string          // Of the database
	failed map[string]bool // Backends that could not be searched, or only partly
}

func (p instancePruner) run(ctx context.Context, cfg *config.Config, names []string) error {
	found, id, backends, err := p.find(ctx, cfg)
	if err != nil {
		return err
	}
	if len(found) > 0 {
		if err := p.list(found); err != nil {
			return err
		}
	} else if len(p.failed) == 0 {
		fmt.Fprintln(p.out, "No leftover instances")
	}

	hint := "use --yes to delete without a question"
	var chosen []runner.Leftover
	if len(names) > 0 {
		if chosen = p.choose(found, names); chosen == nil {
			return errors.New("nothing was deleted")
		}
	} else {
		hint = "use --yes with the names of the instances to delete them without a question"
		for _, l := range found {
			if l.Kind == runner.LeftoverOwn {
				chosen = append(chosen, l)
			}
		}
		if len(chosen) == 0 {
			return p.result(0)
		}
	}
	if ok, err := p.approve(pruneQuestion(chosen, len(names) > 0), hint); err != nil {
		return err
	} else if !ok {
		return p.result(0)
	}
	fmt.Fprintln(p.out)
	return p.remove(ctx, chosen, id, backends)
}

// find looks for leftovers, and also returns the server ID that it used. The database is
// closed afterwards, since it could not be restored while the question is open.
func (p instancePruner) find(ctx context.Context, cfg *config.Config) (found []runner.Leftover, id string, backends map[string]types.Backend, err error) {
	s, closeStore, err := openExisting(p.path)
	if err != nil {
		return nil, "", nil, err
	}
	defer func() { err = errors.Join(err, closeStore()) }()

	if id, err = readServerID(s, p.path); err != nil {
		return nil, "", nil, err
	}
	if backends, err = instanceBackends(cfg); err != nil {
		return nil, "", nil, err
	}
	found, failed, err := runner.FindLeftovers(ctx, s, backends, id)
	if err != nil {
		return nil, "", nil, fmt.Errorf("failed to list runners: %w", err)
	}
	for _, name := range slices.Sorted(maps.Keys(failed)) {
		p.searchFailed(name, failed[name])
	}
	return found, id, backends, nil
}

// searchFailed prints the error of a backend, once for each.
func (p instancePruner) searchFailed(backend string, err error) {
	if !p.failed[backend] {
		fmt.Fprintf(p.out, "Failed to search %s: %s\n", printable(backend), printable(err.Error()))
	}
	p.failed[backend] = true
}

// list prints a table of leftovers, and how to delete those that need more than a yes.
func (p instancePruner) list(found []runner.Leftover) error {
	if len(p.failed) > 0 {
		fmt.Fprintln(p.out)
	}
	unknown, others := false, false
	w := tabwriter.NewWriter(p.out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "BACKEND\tNAME\tCREATED\tCREATED BY")
	for _, l := range found {
		created, by := "-", ""
		if !l.CreatedAt.IsZero() {
			created = l.CreatedAt.UTC().Format("2006-01-02 15:04")
		}
		switch l.Kind {
		case runner.LeftoverOwn:
			by = "this server"
		case runner.LeftoverOther:
			by, others = "another arvm server", true
		case runner.LeftoverCopy:
			by, others = "copy of "+printable(l.CopyOf), true
		case runner.LeftoverUnknown:
			by, unknown = "unknown", true
		default:
			by, others = "unknown mark", true
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", printable(l.Backend), printable(l.Name), created, by)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if unknown || others {
		fmt.Fprintln(p.out)
	}
	if unknown {
		fmt.Fprintln(p.out, `Those created by "unknown" are only deleted by name: arvm instance prune <name>`)
	}
	if others {
		fmt.Fprintln(p.out, "arvm does not delete those of another server, copies, or those with an unknown mark. Use the tool of their backend.")
	}
	return nil
}

// choose returns the leftovers with the names. If one cannot be deleted, it says why for
// each such name, and returns nil.
func (p instancePruner) choose(found []runner.Leftover, names []string) []runner.Leftover {
	var chosen []runner.Leftover
	seen := make(map[string]bool)
	refused := false
	refuse := func(name, reason string) {
		if !refused {
			fmt.Fprintln(p.out)
		}
		refused = true
		fmt.Fprintf(p.out, "Cannot delete %s: %s\n", printable(name), reason)
	}
	for _, name := range names {
		if seen[name] {
			continue
		}
		seen[name] = true

		var matches []runner.Leftover
		var on []string
		for _, l := range found {
			if l.Name == name {
				matches, on = append(matches, l), append(on, printable(l.Backend))
			}
		}
		switch {
		case len(matches) == 0 && len(p.failed) > 0:
			var failed []string
			for _, backend := range slices.Sorted(maps.Keys(p.failed)) {
				failed = append(failed, printable(backend))
			}
			refuse(name, "it was not found, and these backends could not be searched: "+strings.Join(failed, ", "))
		case len(matches) == 0:
			refuse(name, "it is not a leftover instance")
		case len(matches) > 1:
			refuse(name, "it is on several backends: "+strings.Join(on, ", "))
		case matches[0].Kind == runner.LeftoverOwn || matches[0].Kind == runner.LeftoverUnknown:
			chosen = append(chosen, matches[0])
		case matches[0].Kind == runner.LeftoverOther:
			refuse(name, "another arvm server created it")
		case matches[0].Kind == runner.LeftoverCopy:
			refuse(name, "it is a copy of "+printable(matches[0].CopyOf))
		default:
			refuse(name, "its mark is unknown")
		}
	}
	if refused {
		return nil
	}
	return chosen
}

// pruneQuestion returns the question before a deletion. With --yes, it is only shown.
func pruneQuestion(chosen []runner.Leftover, named bool) string {
	var names, unknown []string
	for _, l := range chosen {
		names = append(names, printable(l.Name))
		if l.Kind == runner.LeftoverUnknown {
			unknown = append(unknown, printable(l.Name))
		}
	}
	q := fmt.Sprintf("Delete %s that this server created?", count(len(chosen), "instance"))
	if named {
		q = fmt.Sprintf("Delete %s?", strings.Join(names, ", "))
	}
	if len(chosen) == 1 {
		q += " A job that still runs on it fails."
	} else {
		q += " Jobs that still run on them fail."
	}
	if len(unknown) > 0 {
		them := "them"
		if len(unknown) == 1 {
			them = "it"
		}
		q += fmt.Sprintf(" It is not known who created %s. Another arvm server may use %s.", strings.Join(unknown, ", "), them)
	}
	return q
}

// remove deletes the chosen leftovers that have not changed. The database stays open, so
// that no other one can be restored in the meantime.
func (p instancePruner) remove(ctx context.Context, chosen []runner.Leftover, id string, backends map[string]types.Backend) (err error) {
	s, closeStore, err := openExisting(p.path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, closeStore()) }()

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)

	failed := 0
	for i, l := range chosen {
		if ctx.Err() != nil {
			return fmt.Errorf("canceled, %s left", count(len(chosen)-i, "instance"))
		}
		current := func() (string, error) { return readServerID(s, p.path) }
		deletion, err := runner.DeleteLeftover(ctx, s, backends[l.Backend], l, id, current)
		switch name := printable(l.Name); {
		case err != nil:
			failed++
			fmt.Fprintf(p.out, "Failed to delete %s: %s\n", name, printable(err.Error()))
		case deletion.Kept != "":
			fmt.Fprintf(p.out, "Kept %s: %s\n", name, deletion.Kept)
		default:
			fmt.Fprintf(p.out, "Deleted %s\n", name)
		}
		if deletion.ListErr != nil {
			p.searchFailed(l.Backend, deletion.ListErr)
		}
	}
	return p.result(failed)
}

// result returns an error that only has numbers, since the reasons were printed.
func (p instancePruner) result(failed int) error {
	var parts []string
	if n := len(p.failed); n > 0 {
		parts = append(parts, "failed to search "+count(n, "backend"))
	}
	if failed > 0 {
		parts = append(parts, "failed to delete "+count(failed, "instance"))
	}
	if len(parts) == 0 {
		return nil
	}
	return errors.New(strings.Join(parts, ", "))
}
