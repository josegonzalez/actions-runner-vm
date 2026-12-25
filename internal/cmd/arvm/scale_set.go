package arvm

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/github"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
)

var scaleSetCmd = &cobra.Command{
	Use:   "scale-set",
	Short: "Manage runner scale sets on GitHub",
	Long:  `Commands for managing the runner scale sets that arvm created on GitHub.`,
}

var scaleSetPruneCmd = &cobra.Command{
	Use:   "prune",
	Short: "Delete scale sets that no pool uses",
	Long: `List the scale sets on GitHub that have the scale_set_prefix of the
configuration and that none of its pools uses, and delete them after a
question. A change to the labels of a pool leaves such a scale set behind.

Scale sets with registered runners or running jobs are listed, but kept, and so
are those that a running server is connected to. arvm cannot see whether a
stopped server with the same prefix uses a scale set.

It does not need a running server, but the configuration and the private key.`,
	Args: cobra.NoArgs,
	RunE: runScaleSetPrune,
}

var scaleSetPruneYes bool

func init() {
	rootCmd.AddCommand(scaleSetCmd)
	scaleSetCmd.AddCommand(scaleSetPruneCmd)

	scaleSetPruneCmd.Flags().BoolVarP(&scaleSetPruneYes, "yes", "y", false, "delete without a question")
}

func runScaleSetPrune(cmd *cobra.Command, args []string) error {
	cfg, _, err := loadConfig(cmd)
	if err != nil {
		return err
	}
	// The errors from here on are not about how the command is used
	cmd.SilenceUsage = true
	// A mistake in the pools could make their scale sets look unused
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}
	if !cfg.GitHub.Configured() {
		return errors.New("the configuration has no github section, and only GitHub has scale sets")
	}

	client, err := github.NewClient(cfg.GitHub, metrics.New(), logging.NewWithOutput("error", cmd.ErrOrStderr()))
	if err != nil {
		return fmt.Errorf("failed to initialize GitHub client: %w", err)
	}
	return pruner{
		api:      client.ScaleSets(),
		in:       cmd.InOrStdin(),
		out:      cmd.OutOrStdout(),
		terminal: hasTerminal(),
		yes:      scaleSetPruneYes,
	}.run(context.Background(), cfg)
}

// hasTerminal reports whether someone can read and answer a question. Tests
// replace it.
var hasTerminal = func() bool {
	return isatty.IsTerminal(os.Stdin.Fd()) && isatty.IsTerminal(os.Stdout.Fd())
}

// pruner deletes the unused scale sets of a configuration.
type pruner struct {
	api      github.ScaleSetAPI
	in       io.Reader
	out      io.Writer
	terminal bool // Whether someone can read and answer a question
	yes      bool
}

// run returns errors that are safe to print, since they can have text from GitHub.
func (p pruner) run(ctx context.Context, cfg *config.Config) error {
	if err := p.prune(ctx, cfg); err != nil {
		return errors.New(printable(err.Error()))
	}
	return nil
}

func (p pruner) prune(ctx context.Context, cfg *config.Config) error {
	// Disabled pools count too, since they keep their scale set
	groups := pool.NewManager(cfg.Pools, nil, logging.NewWithOutput("error", io.Discard)).Groups()
	scope, prefix := cfg.GitHub.Scope.Name, cfg.GitHub.ScaleSetPrefix

	sets, err := github.UnusedScaleSets(ctx, p.api, prefix, groups)
	if err != nil {
		return err
	}
	if len(sets) == 0 {
		fmt.Fprintf(p.out, "No unused scale sets with the prefix %q in %s\n", prefix, scope)
		return nil
	}

	fmt.Fprintf(p.out, "Unused scale sets with the prefix %q in %s:\n\n", prefix, scope)
	if err := p.list(sets); err != nil {
		return err
	}

	var unused []github.ScaleSet
	waiting := 0
	for _, set := range sets {
		if set.InUse() == "" {
			unused = append(unused, set)
			waiting += set.WaitingJobs()
		}
	}
	if len(unused) == 0 {
		fmt.Fprintln(p.out, "\nNothing to delete")
		return nil
	}

	summary := summary(len(unused), waiting, scope, prefix)
	if p.yes {
		fmt.Fprintf(p.out, "\n%s\n", summary)
	} else {
		if !p.terminal {
			return errors.New("nothing was deleted, since there is no terminal to confirm it: use --yes to delete without a question")
		}
		if !confirm(p.in, p.out, summary) {
			fmt.Fprintln(p.out, "Nothing was deleted")
			return nil
		}
	}

	// Ctrl-C must not leave a session open, unless it is pressed again
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)

	fmt.Fprintln(p.out)
	failed := 0
	for i, set := range unused {
		if ctx.Err() != nil {
			return fmt.Errorf("canceled, %s left", count(len(unused)-i, "scale set"))
		}
		kept, err := github.DeleteUnused(ctx, p.api, set)
		switch {
		case err != nil:
			failed++
			fmt.Fprintf(p.out, "Failed to delete %s: %s\n", set.Name, printable(err.Error()))
		case kept != "":
			fmt.Fprintf(p.out, "Kept %s: %s\n", set.Name, kept)
		default:
			fmt.Fprintf(p.out, "Deleted %s\n", set.Name)
		}
	}
	if failed > 0 {
		return fmt.Errorf("failed to delete %s", count(failed, "scale set"))
	}
	return nil
}

// list prints a table of scale sets.
func (p pruner) list(sets []github.ScaleSet) error {
	w := tabwriter.NewWriter(p.out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tLABELS\tCREATED\tWAITING JOBS\tRUNNERS\tDELETE")
	for _, set := range sets {
		jobs, runners, action := "unknown", "unknown", "yes"
		if n := set.Statistics; n != nil {
			jobs, runners = fmt.Sprint(set.WaitingJobs()), fmt.Sprint(n.TotalRegisteredRunners)
		}
		if reason := set.InUse(); reason != "" {
			action = "no, " + reason
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", set.Name, quoted(set.Labels),
			set.Created.UTC().Format(time.DateOnly), jobs, runners, action)
	}
	return w.Flush()
}

// confirm asks a question. Only y and yes count as a yes.
func confirm(in io.Reader, out io.Writer, question string) bool {
	fmt.Fprintf(out, "\n%s [y/N] ", question)
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil {
		// Without a line break, the answer was not confirmed
		fmt.Fprintln(out)
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}

// summary returns the question before a deletion. With --yes, it is only shown.
func summary(sets, waiting int, scope, prefix string) string {
	them := "them"
	if sets == 1 {
		them = "it"
	}
	q := fmt.Sprintf("Delete %s in %s?", count(sets, "scale set"), scope)
	if waiting > 0 {
		q += fmt.Sprintf(" %s may have to be run again.", count(waiting, "waiting job"))
	}
	return q + fmt.Sprintf(" Another arvm server with the prefix %q may use %s.", prefix, them)
}

// count returns a number with a noun.
func count(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return fmt.Sprintf("%d %s", n, noun)
}

// quoted lists labels, so that none can look like another column.
func quoted(labels []string) string {
	list := make([]string, 0, len(labels))
	for _, label := range labels {
		list = append(list, strconv.Quote(label))
	}
	return printable(strings.Join(list, ","))
}

// maxTextLength limits how many characters of a text from elsewhere are printed.
const maxTextLength = 500

// printable shortens a text and cleans it like cleanText.
func printable(s string) string {
	if text := []rune(s); len(text) > maxTextLength {
		return cleanText(string(text[:maxTextLength])) + "..."
	}
	return cleanText(s)
}

// cleanText replaces characters that could control a terminal or break a table.
func cleanText(s string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return '?'
		}
		return r
	}, s)
}
