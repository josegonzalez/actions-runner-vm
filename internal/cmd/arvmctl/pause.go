package arvmctl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/signal"
	"syscall"
	"time"

	"github.com/josegonzalez/actions-runner-vm/pkg/client"
	"github.com/spf13/cobra"
)

var pauseCmd = &cobra.Command{
	Use:   "pause",
	Short: "Create no runners and remove those without a job",
	Long: `Pause arvm, for example before an update. It creates no runners until
arvmctl resume, also after a restart, and removes those that have no job. Jobs
that are running go on, and new ones wait.

The command returns at once. With --wait, it returns once no runner is left.
Ctrl-C ends the waiting, but not the pause.`,
	Args: cobra.NoArgs,
	RunE: runPause,
}

var resumeCmd = &cobra.Command{
	Use:   "resume",
	Short: "End a pause",
	Long:  `Let arvm create runners again after arvmctl pause. Disabled pools stay disabled.`,
	Args:  cobra.NoArgs,
	RunE:  runResume,
}

var pauseWait bool

func init() {
	rootCmd.AddCommand(pauseCmd, resumeCmd)
	pauseCmd.Flags().BoolVarP(&pauseWait, "wait", "w", false, "wait until no runner is left")
}

func runPause(cmd *cobra.Command, args []string) error {
	c := client.New(serverURL, apiToken)
	if err := c.Pause(cmd.Context()); err != nil {
		return fmt.Errorf("failed to pause arvm: %w", err)
	}
	fmt.Fprintln(cmd.OutOrStdout(), "arvm is paused")
	if !pauseWait {
		return nil
	}
	// The errors from here on are not about how the command is used
	cmd.SilenceUsage = true

	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	out := &cleanWriter{w: cmd.OutOrStdout()}
	w := drainWait{client: c, out: out, interval: 2 * time.Second, stuckAfter: time.Minute}
	err := w.run(ctx)
	if ctx.Err() != nil {
		err = errors.New("stopped waiting, but arvm stays paused")
	}
	return errors.Join(err, out.Close())
}

func runResume(cmd *cobra.Command, args []string) error {
	if err := client.New(serverURL, apiToken).Resume(cmd.Context()); err != nil {
		return fmt.Errorf("failed to resume arvm: %w", err)
	}
	fmt.Fprintln(cmd.OutOrStdout(), "arvm is not paused any more")
	return nil
}

// drainWait waits until a paused arvm has no runners.
type drainWait struct {
	client     *client.Client
	out        io.Writer
	interval   time.Duration
	stuckAfter time.Duration // Without a change, before it says what may be in the way
}

func (w drainWait) run(ctx context.Context) error {
	last, since, told := 0, time.Now(), false
	for {
		status, err := w.client.GetPause(ctx)
		if err != nil {
			return fmt.Errorf("failed to check whether arvm is paused: %w", err)
		}
		if !status.Paused {
			return errors.New("arvm was resumed meanwhile, so it creates runners again")
		}
		runners, err := w.client.ListRunners(ctx, "", "")
		if err != nil {
			return fmt.Errorf("failed to list runners: %w", err)
		}
		var left []client.Runner
		for _, r := range runners {
			// The record of a failed runner stays for a while so that it can be inspected
			if r.State != "failed" || r.InstanceID != "" {
				left = append(left, r)
			}
		}
		if len(left) == 0 {
			w.finish(len(runners), status.WaitingJobs)
			return nil
		}

		if len(left) != last {
			fmt.Fprintf(w.out, "%s left\n", plural(len(left), "runner", "runners"))
			last, since, told = len(left), time.Now(), false
		} else if !told && time.Since(since) >= w.stuckAfter {
			w.explain(ctx, left)
			told = true
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(w.interval):
		}
	}
}

// finish prints what is left at the end.
func (w drainWait) finish(failed, waiting int) {
	fmt.Fprintln(w.out, "No runner has to be waited for")
	if failed > 0 {
		fmt.Fprintf(w.out, "%s kept\n", plural(failed, "failed runner is", "failed runners are"))
	}
	if waiting > 0 {
		fmt.Fprintf(w.out, "%s until arvm resumes\n", plural(waiting, "job waits", "jobs wait"))
	}
}

// explain prints the runners that are left although they are not known to have a job.
func (w drainWait) explain(ctx context.Context, runners []client.Runner) {
	unavailable := map[string]bool{}
	// Without an answer, only the reason is missing
	if pools, err := w.client.ListPools(ctx); err == nil {
		for _, p := range pools {
			if p.Available != nil && !*p.Available {
				unavailable[p.Backend] = true
			}
		}
	}
	for _, r := range runners {
		switch {
		case r.State == "busy":
		case r.InstanceID != "" && unavailable[r.BackendType]:
			fmt.Fprintf(w.out, "  %s is %s. Its instance cannot be deleted until the backend %s works again\n", r.Name, r.State, r.BackendType)
		default:
			fmt.Fprintf(w.out, "  %s is %s\n", r.Name, r.State)
		}
	}
}

func plural(n int, one, more string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, more)
}
