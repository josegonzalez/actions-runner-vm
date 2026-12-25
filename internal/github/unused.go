package github

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/actions/scaleset"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
)

const (
	// pruneOwner is the name of the sessions that DeleteUnused opens.
	pruneOwner = "arvm scale-set prune"
	// openTimeout and closeTimeout limit the requests about these sessions, which
	// go on if the command is canceled, so that no session stays open.
	openTimeout  = 30 * time.Second
	closeTimeout = 10 * time.Second
	// maxNumber is the highest number of jobs or runners that arvm believes.
	maxNumber = 1_000_000
)

// UnusedMessage and UnusedAdvice describe a scale set that no pool uses. The
// command that deletes it comes after the advice.
const (
	UnusedMessage = "No pool uses this scale set."
	UnusedAdvice  = "If no other arvm server does, delete it with: "
)

// ScaleSetLister lists the scale sets of a runner group.
type ScaleSetLister interface {
	ListRunnerScaleSets(ctx context.Context, runnerGroupID int) ([]scaleset.RunnerScaleSet, error)
}

// ScaleSetAPI is the part of the scale set API that finds and deletes unused
// scale sets.
type ScaleSetAPI interface {
	ScaleSetLister
	// GetRunnerScaleSetByID returns ErrScaleSetGone if there is none.
	GetRunnerScaleSetByID(ctx context.Context, id int) (*scaleset.RunnerScaleSet, error)
	// DeleteRunnerScaleSet returns ErrScaleSetGone if there is none.
	DeleteRunnerScaleSet(ctx context.Context, id int) error
	// OpenSession returns ErrScaleSetConnected if there is another session, and
	// ErrScaleSetGone if there is no such scale set.
	OpenSession(ctx context.Context, id int) (ScaleSetSession, error)
}

// ScaleSetSession is an open session that cannot receive messages or jobs. No
// server can connect to the scale set until it is closed.
type ScaleSetSession interface {
	Session() scaleset.RunnerScaleSetSession
	Close(ctx context.Context) error
}

var (
	// ErrScaleSetGone means that a scale set does not exist anymore.
	ErrScaleSetGone = errors.New("the scale set does not exist")
	// ErrScaleSetConnected means that a server receives the jobs of a scale set.
	ErrScaleSetConnected = errors.New("an arvm server is connected to the scale set")
)

// ScaleSets returns the API for the scale sets of the client's scope.
func (c *Client) ScaleSets() ScaleSetAPI {
	return scaleSetAdmin{c.scaleSets}
}

// scaleSetAdmin adapts scaleSetCalls to ScaleSetAPI.
type scaleSetAdmin struct {
	scaleSetCalls
}

func (c scaleSetAdmin) GetRunnerScaleSetByID(ctx context.Context, id int) (*scaleset.RunnerScaleSet, error) {
	set, err := c.scaleSetCalls.GetRunnerScaleSetByID(ctx, id)
	if err != nil {
		return nil, markGone(err)
	}
	if set == nil {
		return nil, errors.New("unexpected answer from GitHub: no scale set")
	}
	return set, nil
}

func (c scaleSetAdmin) DeleteRunnerScaleSet(ctx context.Context, id int) error {
	return markGone(c.scaleSetCalls.DeleteRunnerScaleSet(ctx, id))
}

func (c scaleSetAdmin) OpenSession(ctx context.Context, id int) (ScaleSetSession, error) {
	sess, err := c.openSession(ctx, id, pruneOwner)
	if errors.Is(err, scaleset.ConflictError) {
		return nil, ErrScaleSetConnected
	}
	if err != nil {
		return nil, markGone(err)
	}
	return sess, nil
}

// markGone adds ErrScaleSetGone to a 404 about a scale set. Requests for tokens
// can answer 404 too, for example if the app was uninstalled.
func markGone(err error) error {
	if errors.Is(err, scaleset.NotFoundError) && strings.Contains(err.Error(), "/_apis/runtime/runnerscalesets/") {
		return fmt.Errorf("%w: %w", ErrScaleSetGone, err)
	}
	return err
}

// ScaleSet is a scale set that no pool uses.
type ScaleSet struct {
	ID         int
	Name       string
	Labels     []string
	Created    time.Time
	Statistics *scaleset.RunnerScaleSetStatistic // nil if GitHub gives none, or invalid ones
}

// InUse returns why the scale set must not be deleted, or an empty string.
func (s ScaleSet) InUse() string {
	return inUse(s.Statistics)
}

// WaitingJobs returns how many jobs wait for the scale set. It can be too high,
// but should not be too low.
func (s ScaleSet) WaitingJobs() int {
	return waitingJobs(s.Statistics)
}

func inUse(n *scaleset.RunnerScaleSetStatistic) string {
	if n == nil || !validNumbers(n) {
		return "GitHub does not say whether it has runners or jobs"
	}
	if n.TotalRunningJobs > 0 || n.TotalBusyRunners > 0 {
		return "it has running jobs"
	}
	if n.TotalRegisteredRunners > 0 || n.TotalIdleRunners > 0 {
		return "it has registered runners"
	}
	return ""
}

// validNumbers reports whether numbers can be right. Others could make a sum too
// low, or hide that a scale set is in use.
func validNumbers(n *scaleset.RunnerScaleSetStatistic) bool {
	for _, number := range []int{
		n.TotalAvailableJobs, n.TotalAcquiredJobs, n.TotalAssignedJobs, n.TotalRunningJobs,
		n.TotalRegisteredRunners, n.TotalBusyRunners, n.TotalIdleRunners,
	} {
		if number < 0 || number > maxNumber {
			return false
		}
	}
	return true
}

func waitingJobs(n *scaleset.RunnerScaleSetStatistic) int {
	if n == nil {
		return 0
	}
	// Without a server that acquires them, jobs may stay available. GitHub does not
	// document whether these numbers overlap.
	return n.TotalAvailableJobs + n.TotalAcquiredJobs + max(n.TotalAssignedJobs-n.TotalRunningJobs, 0)
}

// UnusedScaleSets returns the scale sets with a prefix that no group uses, with
// their numbers.
func UnusedScaleSets(ctx context.Context, api ScaleSetAPI, prefix string, groups []pool.Group) ([]ScaleSet, error) {
	sets, err := unusedScaleSets(ctx, api, prefix, groups)
	if err != nil {
		return nil, fmt.Errorf("failed to list scale sets: %w", err)
	}

	unused := make([]ScaleSet, 0, len(sets))
	for _, set := range sets {
		if set.Statistics == nil {
			current, err := api.GetRunnerScaleSetByID(ctx, set.ID)
			if errors.Is(err, ErrScaleSetGone) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("failed to read scale set %s: %w", set.Name, err)
			}
			set.Statistics = current.Statistics
		}
		if set.Statistics != nil && !validNumbers(set.Statistics) {
			set.Statistics = nil
		}
		unused = append(unused, ScaleSet{
			ID: set.ID, Name: set.Name, Labels: labelNames(set), Created: set.CreatedOn, Statistics: set.Statistics,
		})
	}
	return unused, nil
}

// unusedScaleSets returns the scale sets with a prefix that no group uses. Names
// with a longer prefix, which can belong to another server, do not count.
func unusedScaleSets(ctx context.Context, api ScaleSetLister, prefix string, groups []pool.Group) ([]scaleset.RunnerScaleSet, error) {
	sets, err := api.ListRunnerScaleSets(ctx, defaultRunnerGroupID)
	if err != nil {
		return nil, err
	}

	used := make(map[string]bool)
	for _, g := range groups {
		used[scaleSetName(prefix, g)] = true
	}
	pattern := regexp.MustCompile("^" + regexp.QuoteMeta(prefix) + "-[0-9a-f]{12}$")

	var unused []scaleset.RunnerScaleSet
	for _, set := range sets {
		if pattern.MatchString(set.Name) && !used[set.Name] {
			unused = append(unused, set)
		}
	}
	return unused, nil
}

func labelNames(set scaleset.RunnerScaleSet) []string {
	labels := make([]string, 0, len(set.Labels))
	for _, label := range set.Labels {
		labels = append(labels, label.Name)
	}
	return labels
}

// DeleteUnused deletes a scale set, unless it is in use by now or more jobs wait
// for it than before. It then returns why it was kept. A scale set that does not
// exist anymore counts as deleted.
func DeleteUnused(ctx context.Context, api ScaleSetAPI, set ScaleSet) (kept string, err error) {
	kept, err = deleteUnused(ctx, api, set)
	switch {
	case errors.Is(err, ErrScaleSetGone):
		return "", nil
	case errors.Is(err, ErrScaleSetConnected):
		return ErrScaleSetConnected.Error(), nil
	}
	return kept, err
}

func deleteUnused(ctx context.Context, api ScaleSetAPI, set ScaleSet) (kept string, err error) {
	// The session keeps a server from connecting for a moment, so it is not opened
	// for a scale set that is known to be in use
	numbers, err := readAgain(ctx, api, set)
	if err != nil {
		return "", err
	}
	if numbers != nil {
		if reason := changed(numbers, set); reason != "" {
			return reason, nil
		}
	}
	if kept, err = checkInSession(ctx, api, set); kept != "" || err != nil {
		return kept, err
	}
	return "", api.DeleteRunnerScaleSet(ctx, set.ID)
}

// checkInSession checks a scale set while no server can connect to it. The
// session is closed before the deletion, as GitHub's own controller does.
func checkInSession(ctx context.Context, api ScaleSetAPI, set ScaleSet) (kept string, err error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	openCtx, cancelOpen := context.WithTimeout(context.WithoutCancel(ctx), openTimeout)
	defer cancelOpen()
	sess, err := api.OpenSession(openCtx, set.ID)
	if err != nil {
		return "", err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
		defer cancel()
		if closeErr := sess.Close(closeCtx); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("failed to close message session: %w", closeErr))
		}
	}()

	numbers, err := readAgain(ctx, api, set)
	if err != nil {
		return "", err
	}
	initial := sess.Session().Statistics
	if numbers == nil {
		numbers = initial
	}
	if initial != nil {
		if reason := changed(initial, set); reason != "" {
			return reason, nil
		}
	}
	return changed(numbers, set), nil
}

// readAgain returns the current numbers of a scale set, or nil if GitHub gives
// none.
func readAgain(ctx context.Context, api ScaleSetAPI, set ScaleSet) (*scaleset.RunnerScaleSetStatistic, error) {
	current, err := api.GetRunnerScaleSetByID(ctx, set.ID)
	if err != nil {
		return nil, err
	}
	if current.ID != set.ID || current.Name != set.Name {
		return nil, fmt.Errorf("unexpected answer from GitHub: scale set %q with ID %d", current.Name, current.ID)
	}
	return current.Statistics, nil
}

// changed returns why a scale set must be kept with its current numbers, or an
// empty string.
func changed(numbers *scaleset.RunnerScaleSetStatistic, set ScaleSet) string {
	if reason := inUse(numbers); reason != "" {
		return reason
	}
	if waitingJobs(numbers) > set.WaitingJobs() {
		return "more jobs wait for it than before"
	}
	return ""
}
