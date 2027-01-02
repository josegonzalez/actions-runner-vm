// Package doctor checks the setup of an arvm server without changing it.
package doctor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/diskspace"
	"github.com/josegonzalez/actions-runner-vm/internal/github"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/shell"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

const (
	docs   = "https://github.com/josegonzalez/actions-runner-vm/blob/main/docs/"
	issues = "https://github.com/josegonzalez/actions-runner-vm/issues"

	// privacy is printed before the last line.
	privacy = "This output can have names, paths, IDs and addresses. Check it before you post it publicly."

	// checkLimit is how long each check may take, except for those of backends.
	checkLimit = 10 * time.Second
	// cleanLimit is how long the end waits for checks that were left behind, so that
	// they delete temporary files. The output of a stopped command can stay open for
	// 5 seconds.
	cleanLimit = 7 * time.Second
	// stopLimit is how long a check may take to end after that. It is then left
	// behind, since a command or file system may never answer.
	stopLimit = time.Second
)

// Status is the outcome of a check.
type Status string

const (
	OK      Status = "ok"
	Warning Status = "warning"
	Problem Status = "problem"
	Skipped Status = "skipped"
)

// Result is what a check found.
type Result struct {
	Status Status
	Text   string
	// Fix is only for Warning and Problem. It is printed as it is, since it can have
	// a command, so every part of it that is not from arvm must be clean.
	Fix string

	// command is printed after Text, but as it is, like Fix.
	command string

	// more has other lines of the same check
	more []Result

	// learned keeps what later checks need. A check that takes too long goes on in
	// the background, so it must not do that itself.
	learned func()
}

func ok(format string, args ...any) Result {
	return Result{Status: OK, Text: fmt.Sprintf(format, args...)}
}

func skipped(format string, args ...any) Result {
	return Result{Status: Skipped, Text: fmt.Sprintf(format, args...)}
}

func warning(text, fix string) Result { return Result{Status: Warning, Text: text, Fix: fix} }
func problem(text, fix string) Result { return Result{Status: Problem, Text: text, Fix: fix} }

// Options are what the checks need to know about the machine. Only Load,
// Printable and Out are required.
type Options struct {
	// Load reads the configuration, and returns the path of its file if it is known,
	// also with an error.
	Load func() (*config.Config, string, error)
	// Printable shortens a text and replaces characters that control a terminal.
	Printable func(string) string
	Out       io.Writer

	Program string                           // Path of arvm, for the commands of fixes
	GOOS    string                           // Operating system
	Euid    func() int                       // The user that runs the checks
	Free    func(dir string) (uint64, error) // Free bytes for this user
	Home    func() (string, error)           // Home directory of this user
	Now     func() time.Time
	Lookup  func(name string) (*user.User, error)
	Owner   func(path string, info fs.FileInfo) (uid int, mode fs.FileMode)
	Limit   time.Duration // For each check, except for those of backends
	// BackendLimit is for each check that asks a backend. By default, it is the limit
	// of the server
	BackendLimit time.Duration
}

// check is one line of the output, or more if it finds several things.
type check struct {
	name  string
	needs []string // Names of earlier checks that must not find a problem
	slow  string   // What to do if it takes too long
	run   func(ctx context.Context) []Result
	limit time.Duration // Options.Limit if it is 0
	// backend is set for a backend, without which arvm may still start
	backend bool
}

type doctor struct {
	Options
	secrets []string
	quiet   *logging.Logger

	cfg          *config.Config
	path         string   // Of the configuration
	addr         net.Addr // Where the API would listen, if it is known
	openName     bool     // Whether the name in api.listen has an address that others can reach
	inspector    *github.Inspector
	installation *github.Installation

	changed          map[string]bool     // Whether a pool is enabled, if a command changed that
	backends         map[string][]Result // By the name of the check
	running          sync.WaitGroup      // Checks, also those that were left behind
	width            int
	failed           map[string]bool // Checks that found a problem or were skipped
	problems, warned int
}

// Run runs all checks and prints what they find. It returns the number of
// problems.
func Run(ctx context.Context, opts Options) (problems int, err error) {
	d := &doctor{Options: opts, quiet: logging.NewWithOutput("fatal", io.Discard), failed: map[string]bool{}, changed: map[string]bool{}}
	d.setDefaults()
	defer d.wait()

	first := d.configurationCheck()
	found := d.try(ctx, first)
	if ctx.Err() != nil {
		return 0, errStopped
	}
	checks := d.checks(found[0].Status == OK)
	for _, c := range append(checks, first) {
		d.width = max(d.width, len([]rune(d.clean(c.name))))
	}

	if err := d.report(first, found); err != nil {
		return d.problems, err
	}
	for _, c := range checks {
		found := d.backends[c.name]
		if c.backend && found == nil {
			d.tryBackends(ctx, checks)
			found = d.backends[c.name]
		} else if !c.backend {
			found = d.try(ctx, c)
		}
		if ctx.Err() != nil {
			return d.problems, errStopped
		}
		if err := d.report(c, found); err != nil {
			return d.problems, err
		}
	}
	_, err = fmt.Fprintf(d.Out, "\n%s\n%s, %s\n", privacy, count(d.problems, "problem"), count(d.warned, "warning"))
	return d.problems, err
}

var errStopped = errors.New("stopped before all checks were done")

// wait waits for the checks that were left behind.
func (d *doctor) wait() {
	done := make(chan struct{})
	go func() {
		d.running.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(cleanLimit):
	}
}

// tryBackends runs the checks of all backends at the same time, like arvm serve
// starts them. It starts without those that do not work, unless none does. That is
// still a problem if no enabled pool has a backend that works.
func (d *doctor) tryBackends(ctx context.Context, checks []check) {
	checks = slices.DeleteFunc(slices.Clone(checks), func(c check) bool { return !c.backend })
	results := make([][]Result, len(checks))
	var wg sync.WaitGroup
	for i, c := range checks {
		wg.Go(func() { results[i] = d.try(ctx, c) })
	}
	wg.Wait()

	fails := func(r Result) bool { return r.Status == Problem }
	starts := slices.ContainsFunc(results, func(found []Result) bool { return !slices.ContainsFunc(found, fails) })
	pools := map[string][]string{} // Names of the enabled pools by the check of their backend
	for _, p := range d.cfg.Pools {
		enabled, changed := d.changed[p.Name]
		if enabled || !changed && p.IsEnabled() {
			name := backendCheck(p.Backend)
			pools[name] = append(pools[name], p.Name)
		}
	}
	d.backends = map[string][]Result{}
	useful := false
	for i, c := range checks {
		d.backends[c.name] = results[i]
		useful = useful || len(pools[c.name]) > 0 && !slices.ContainsFunc(results[i], fails)
	}
	for i, c := range checks {
		for j, r := range results[i] {
			if !starts || !fails(r) {
				continue
			}
			text, status := "arvm starts without this backend", Warning
			if using := pools[c.name]; len(using) > 0 {
				text += ", so there are no runners for " + poolNames(using)
				if !useful {
					status = Problem
				}
			}
			results[i][j] = Result{Status: status, Text: text + ": " + r.Text, Fix: r.Fix}
			d.failed[c.name] = true
		}
	}
}

// maxNames is how many pools a line names, so that the reason after them is not cut
// off.
const maxNames = 3

func poolNames(names []string) string {
	text := "the pool "
	if len(names) > 1 {
		text = "the pools "
	}
	if more := len(names) - maxNames; more > 0 {
		return text + strings.Join(names[:maxNames], ", ") + " and " + strconv.Itoa(more) + " more"
	}
	return text + strings.Join(names, ", ")
}

// try runs a check, unless one that it needs has failed.
func (d *doctor) try(ctx context.Context, c check) []Result {
	for _, name := range c.needs {
		if d.failed[name] {
			return []Result{skipped("needs the check %q above", name)}
		}
	}

	limit := cmp.Or(c.limit, d.Limit)
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	done := make(chan []Result, 1)
	d.running.Add(1)
	go func() {
		defer d.running.Done()
		defer func() {
			if p := recover(); p != nil {
				done <- []Result{problem(fmt.Sprintf("the check failed: %v", p), "Report this at "+issues)}
			}
		}()
		done <- c.run(ctx)
	}()

	var results []Result
	select {
	case results = <-done:
	case <-ctx.Done():
		select {
		case results = <-done:
		case <-time.After(stopLimit):
		}
	}
	// The time limit can look like another error
	failed := slices.ContainsFunc(results, func(r Result) bool { return r.Status != OK })
	if len(results) == 0 || ctx.Err() != nil && failed {
		return []Result{problem(fmt.Sprintf("timed out after %s", limit), c.slow)}
	}
	for _, r := range results {
		if r.learned != nil {
			r.learned()
		}
	}
	return results
}

// report prints and counts what a check found.
func (d *doctor) report(c check, results []Result) error {
	for _, r := range results {
		switch r.Status {
		case Problem:
			d.problems++
			d.failed[c.name] = true
		case Skipped:
			d.failed[c.name] = true
		case Warning:
			d.warned++
		}
		text := d.clean(r.Text)
		if r.command != "" {
			text += " " + d.whole(r.command)
		}
		_, err := fmt.Fprintf(d.Out, "%-8s %-*s  %s\n", r.Status, d.width, d.clean(c.name), text)
		if err == nil && r.Fix != "" {
			_, err = fmt.Fprintf(d.Out, "%-8s Fix: %s\n", "", d.whole(r.Fix))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// checks returns all checks after the one of the configuration. If that failed,
// they are only names.
func (d *doctor) checks(configured bool) []check {
	const configuration = "configuration"
	if !configured {
		var checks []check
		for _, name := range []string{
			"data directory", "database", "disk", "GitHub App", "permissions", "public repositories",
			"runner version", "backends", "sleep", "scale sets",
		} {
			if name != "sleep" || d.GOOS == "darwin" {
				checks = append(checks, check{name: name, needs: []string{configuration}})
			}
		}
		return checks
	}
	return slices.Concat(d.fileChecks(), d.apiChecks(), d.gitHubChecks(), d.giteaChecks(), d.backendChecks(), d.sleepChecks(), d.scaleSetChecks())
}

func (d *doctor) setDefaults() {
	if d.Limit == 0 {
		d.Limit = checkLimit
	}
	if d.BackendLimit == 0 {
		d.BackendLimit = backend.InitializeLimit
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Euid == nil {
		d.Euid = os.Geteuid
	}
	if d.Free == nil {
		d.Free = diskspace.Free
	}
	if d.Home == nil {
		d.Home = os.UserHomeDir
	}
	if d.Lookup == nil {
		d.Lookup = user.Lookup
	}
	if d.Owner == nil {
		d.Owner = func(_ string, info fs.FileInfo) (int, fs.FileMode) { return uidOf(info), info.Mode().Perm() }
	}
	if d.Program == "" {
		d.Program = "arvm"
	}
}

// command returns a shell command that runs arvm with a configuration file, or
// lets it look for one if the path is empty.
func (d *doctor) command(config string, args ...string) string {
	return d.shell(d.arguments(config, args...)...)
}

func (d *doctor) arguments(config string, args ...string) []string {
	words := append([]string{d.Program}, args...)
	if config != "" {
		words = append(words, "--config", absolute(config))
	}
	return words
}

// asUser returns a shell command that runs the checks as another user. There is
// none if someone else than root and that user could replace the program or the
// configuration.
func (d *doctor) asUser(uid int, config string) string {
	paths := []string{d.Program}
	if !filepath.IsAbs(d.Program) {
		return "" // The shell looks for it in PATH
	}
	if config != "" {
		paths = append(paths, config)
	}
	for _, path := range paths {
		if d.onlyBy(absolute(path), uid) != nil {
			return ""
		}
	}
	return d.shell(append([]string{"sudo", "-H", "-u", sudoName(uid)}, d.arguments(config, "doctor")...)...)
}

// asService is asUser for the user of the service in the docs, if there is one.
func (d *doctor) asService(config string) string {
	u, err := d.Lookup(serviceUser)
	if err != nil {
		return ""
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return ""
	}
	return d.asUser(uid, config)
}

// onlyBy returns an error if a user other than root and uid can change a file or
// something on the way to it. The file does not need to exist, but its directory
// does.
func (d *doctor) onlyBy(path string, uid int) error {
	_, err := store.ResolvePath(path, func(path string, info fs.FileInfo) error {
		owner, mode := d.Owner(path, info)
		if owner != 0 && owner != uid || mode&0o022 != 0 {
			return errForeign
		}
		return nil
	})
	return err
}

const runAsServer = "Run this as the user of the server"

// otherUser returns what to do if this user may not read a file that the server
// needs.
func (d *doctor) otherUser(config string) string {
	if d.me() == serviceUser {
		return "Let " + serviceUser + " read the file"
	}
	return suchAs(runAsServer, d.asService(config)) + ". If that is " + who(d.Euid()) + ", let it read the file"
}

// suchAs adds a command to an advice, if there is one.
func suchAs(advice, command string) string {
	if command == "" {
		return advice
	}
	return advice + ", such as: " + command
}

// shell quotes words for a shell. The result is empty if a word cannot be printed
// as it is, since the command would then do something else.
func (d *doctor) shell(words ...string) string {
	for _, word := range words {
		if d.clean(word) != word {
			return ""
		}
	}
	return shell.Join(words...)
}

// count returns a number with a noun.
func count(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return fmt.Sprintf("%d %s", n, noun)
}
