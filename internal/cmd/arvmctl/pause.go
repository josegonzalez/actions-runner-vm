package arvmctl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode"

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
	w := drainWait{client: c, out: out, interval: 2 * time.Second, stuckAfter: time.Minute, giveUpAfter: time.Minute}
	err := w.run(ctx)
	if ctx.Err() != nil {
		err = errors.New("stopped waiting, but this did not end the pause")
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
	client      *client.Client
	out         io.Writer
	interval    time.Duration
	stuckAfter  time.Duration // Without a change, before it says what may be in the way
	giveUpAfter time.Duration // Without an answer of arvm
}

func (w drainWait) run(ctx context.Context) error {
	last, since, told := 0, time.Now(), false
	var failing time.Time // Since when requests fail, or zero
	for {
		status, runners, err := w.state(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if failing.IsZero() {
				failing = time.Now()
			}
			if isRefusal(err) || time.Since(failing) >= w.giveUpAfter {
				return fmt.Errorf("%w. This did not end the pause, and you can run the command again", err)
			}
			if err := w.sleep(ctx); err != nil {
				return err
			}
			continue
		}
		failing = time.Time{}
		if !status.Paused {
			return errors.New("arvm was resumed meanwhile, so it creates runners again")
		}
		var left []client.Runner
		for _, r := range runners {
			// The record of a failed runner stays for a while so that it can be inspected,
			// and so does the machine of a failed job
			if r.State != "kept" && (r.State != "failed" || r.InstanceID != "") {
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

		if err := w.sleep(ctx); err != nil {
			return err
		}
	}
}

func (w drainWait) sleep(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(w.interval):
		return nil
	}
}

// state asks whether arvm is paused, and for its runners.
func (w drainWait) state(ctx context.Context) (*client.PauseStatus, []client.Runner, error) {
	status, err := w.client.GetPause(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to check whether arvm is paused: %w", err)
	}
	runners, err := w.client.ListRunners(ctx, "", "")
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list runners: %w", err)
	}
	if runners == nil {
		return nil, nil, errors.New("failed to list runners: the server sent no list")
	}
	return status, runners, nil
}

// isRefusal reports whether a request failed so that it would fail again.
func isRefusal(err error) bool {
	var status *client.StatusError
	if !errors.As(err, &status) {
		return false
	}
	code := status.StatusCode
	return code >= 400 && code < 500 && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests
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
		if r.State == "busy" {
			continue
		}
		reason := ""
		switch {
		case r.State == "idle" || r.State == "registering":
			provider := "GitHub"
			if r.Provider == "gitea" {
				provider = "Gitea"
			}
			reason = fmt.Sprintf(". %s has not confirmed that it has no job, see the log of arvm", provider)
		case r.InstanceID != "" && unavailable[r.BackendType]:
			reason = fmt.Sprintf(". Its instance cannot be deleted until the backend %s works again", oneLine(r.BackendType))
		}
		fmt.Fprintf(w.out, "  %s is %s%s\n", oneLine(r.Name), oneLine(r.State), reason)
	}
}

// oneLine returns text of the server without line breaks and characters that control a
// terminal.
func oneLine(text string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return '?'
		}
		return r
	}, text)
}

func plural(n int, one, more string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, more)
}
