package dashboard

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/duration"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// Body limits of forms.
const (
	maxConfigBytes = 1 << 20
	maxFormBytes   = 16 << 10
)

// parseForm reads a form of at most limit bytes. It answers and returns false
// if the form cannot be read.
func (d *Dashboard) parseForm(w http.ResponseWriter, r *http.Request, limit int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	err := r.ParseForm()
	if err == nil {
		return true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		d.renderError(w, r, http.StatusRequestEntityTooLarge, "Too large", "The form is too large.")
		return false
	}
	d.renderError(w, r, http.StatusBadRequest, "Invalid form", "The form could not be read.")
	return false
}

// redirect sends a browser without JavaScript to target, with a flash message.
func (d *Dashboard) redirect(w http.ResponseWriter, r *http.Request, target string, kind FlashKind, message string) {
	d.flasher().Add(w, r, Flash{Kind: kind, Message: message})
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// emptyOK answers an htmx request with 200 and no body, which removes the
// element it targets. htmx does not swap a 204.
func (d *Dashboard) emptyOK(w http.ResponseWriter) {
	d.headers().Set(w.Header())
	w.WriteHeader(http.StatusOK)
}

// poolNames returns the names of the pools in the configuration.
func (d *Dashboard) poolNames() []string {
	var names []string
	for _, p := range d.deps.PoolMgr.Snapshot() {
		names = append(names, p.Config.Name)
	}
	return names
}

type stateCount struct {
	State string
	Count int
}

type overviewRow struct {
	Name       string
	InConfig   bool
	Enabled    bool
	Available  bool
	MaxRunners int
	Counts     []stateCount
}

type overviewPage struct {
	Summary   Summary
	States    []runner.State
	Rows      []overviewRow
	CountFail bool
}

func (d *Dashboard) handleOverview(w http.ResponseWriter, r *http.Request) {
	sum, err := Overview(d.deps.Dispatcher, d.deps.PoolMgr, d.deps.Store)
	page := overviewPage{Summary: sum, States: runner.States}
	if err != nil {
		d.deps.Log.Error().Err(err).Msg("Failed to count runners")
		page.CountFail = true
	}

	pools := map[string]PoolSummary{}
	var names []string
	for _, p := range sum.Pools {
		pools[p.Name] = p
		names = append(names, p.Name)
	}
	states := map[string]bool{}
	for _, s := range runner.States {
		states[string(s)] = true
	}
	var extraStates []string
	for key := range sum.Runners {
		if _, ok := pools[key.PoolID]; !ok && !slices.Contains(names, key.PoolID) {
			names = append(names, key.PoolID)
		}
		if !states[key.State] {
			states[key.State] = true
			extraStates = append(extraStates, key.State)
		}
	}
	slices.Sort(names)
	slices.Sort(extraStates)
	for _, s := range extraStates {
		page.States = append(page.States, runner.State(s))
	}
	if sum.Runners != nil {
		for _, name := range names {
			p, inConfig := pools[name]
			row := overviewRow{Name: name, InConfig: inConfig, Enabled: p.Enabled, Available: p.Available, MaxRunners: p.MaxRunners}
			for _, s := range page.States {
				row.Counts = append(row.Counts, stateCount{State: string(s), Count: sum.Runners[store.RunnerGroup{PoolID: name, State: string(s)}]})
			}
			page.Rows = append(page.Rows, row)
		}
	}
	d.render(w, r, http.StatusOK, "overview", "Overview", "overview", page)
}

func (d *Dashboard) handlePause(w http.ResponseWriter, r *http.Request) {
	d.setPaused(w, r, d.deps.PoolMgr.Pause, "arvm is paused")
}

func (d *Dashboard) handleResume(w http.ResponseWriter, r *http.Request) {
	d.setPaused(w, r, d.deps.PoolMgr.Resume, "arvm is not paused any more")
}

// setPaused pauses or resumes arvm with change. The forms load a whole page, since the
// banner is on each.
func (d *Dashboard) setPaused(w http.ResponseWriter, r *http.Request, change func() error, done string) {
	if err := change(); err != nil {
		d.deps.Log.Error().Err(err).Msg("Failed to pause or resume arvm")
		d.redirect(w, r, "/", FlashError, "That did not work: "+err.Error())
		return
	}
	d.redirect(w, r, "/", FlashSuccess, done)
}

type runnersPage struct {
	Pool    string
	State   string
	Pools   []string
	States  []runner.State
	Runners []*runner.Runner
}

func (d *Dashboard) handleRunners(w http.ResponseWriter, r *http.Request) {
	page := runnersPage{
		Pool:   r.URL.Query().Get("pool"),
		State:  r.URL.Query().Get("state"),
		Pools:  d.poolNames(),
		States: runner.States,
	}
	runners, err := d.deps.RunnerMgr().List(page.Pool, page.State)
	if err != nil {
		d.serverError(w, r, err.Error())
		return
	}
	page.Runners = runners
	d.render(w, r, http.StatusOK, "runners", "Runners", "runners", page)
}

// jobRow is a job with the address of its run, which can be empty.
type jobRow struct {
	*store.Job
	RunURL string
}

type runnerPage struct {
	*runner.Runner
	// Job is nil if the runner has none, or if there is no record of it
	Job *jobRow
}

func (d *Dashboard) handleRunner(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	rn := d.deps.RunnerMgr().Get(id)
	if rn == nil {
		d.notFound(w, r, "Runner "+id+" not found")
		return
	}
	page := runnerPage{Runner: rn}
	if rn.CurrentJobID != 0 {
		job, err := d.deps.Store.GetJobOfRunner(rn.Provider, rn.CurrentJobID, rn.ID)
		if err != nil {
			// The page still shows the job's number
			d.deps.Log.Error().Err(err).Str("runner", rn.ID).Int64("job_id", rn.CurrentJobID).Msg("Failed to load the job of a runner")
		} else if job != nil {
			page.Job = &jobRow{Job: job, RunURL: d.deps.RunURL(job)}
		}
	}
	d.render(w, r, http.StatusOK, "runner", "Runner "+rn.Name, "runners", page)
}

type logsPage struct {
	ID   string
	Logs string
}

func (d *Dashboard) handleRunnerLogs(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	runnerMgr := d.deps.RunnerMgr()
	if follows(r) {
		d.headers().Set(w.Header())
		FollowLogs(r.Context(), d.deps.Closing, w,
			func(ctx context.Context, emit func(string) error) error {
				return runnerMgr.FollowLogs(ctx, id, emit)
			},
			func(w http.ResponseWriter, err error) {
				if errors.Is(err, runner.ErrNotFound) {
					http.Error(w, "Runner "+id+" not found", http.StatusNotFound)
					return
				}
				http.Error(w, "Failed to read the logs of runner "+id+": "+err.Error(), http.StatusInternalServerError)
			},
			&logging.Logger{Logger: d.deps.Log.With().Str("runner", id).Logger()},
		)
		return
	}

	logs, err := runnerMgr.GetLogs(r.Context(), id)
	if errors.Is(err, runner.ErrNotFound) {
		d.notFound(w, r, "Runner "+id+" not found")
		return
	}
	if err != nil {
		d.serverError(w, r, "Failed to read the logs of runner "+id+": "+err.Error())
		return
	}
	d.render(w, r, http.StatusOK, "logs", "Logs of "+id, "runners", logsPage{ID: id, Logs: logs})
}

// follows reports whether a request for logs wants to follow them, as the
// API reads it.
func follows(r *http.Request) bool {
	follow, _ := strconv.ParseBool(r.URL.Query().Get("follow"))
	return follow
}

// confirmPage asks before a change, for browsers without JavaScript.
type confirmPage struct {
	Message string
	Action  string
	Button  string
	Back    string
}

func (d *Dashboard) handleDeleteRunnerConfirm(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	rn := d.deps.RunnerMgr().Get(id)
	if rn == nil {
		d.notFound(w, r, "Runner "+id+" not found")
		return
	}
	d.render(w, r, http.StatusOK, "confirm", "Delete runner", "runners", confirmPage{
		Message: "Delete runner " + rn.Name + " and its instance?",
		Action:  "/runners/" + rn.ID + "/delete",
		Button:  "Delete runner",
		Back:    "/runners/" + rn.ID,
	})
}

func (d *Dashboard) handleDeleteRunner(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	ctx, cancel := context.WithTimeout(r.Context(), d.deps.DeleteWait())
	defer cancel()
	err := d.deps.RunnerMgr().Delete(ctx, id)
	if errors.Is(err, runner.ErrDeleting) {
		message := "Runner " + id + " is being deleted"
		if !isHTMX(r) {
			d.redirect(w, r, "/runners", FlashSuccess, message)
			return
		}
		// The table shows the runner until it is gone
		d.headers().Set(w.Header())
		setSuccessTrigger(w, message)
		w.Header().Set("HX-Reswap", "none")
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if err != nil {
		message := "Failed to delete runner " + id + ": " + err.Error()
		rn, getErr := d.deps.Store.GetRunner(id)
		found := rn != nil || getErr != nil
		if !found {
			message = "Runner " + id + " not found"
		}
		switch {
		case !isHTMX(r):
			d.redirect(w, r, "/runners", FlashError, message)
		case found:
			d.serverError(w, r, message)
		default:
			d.notFound(w, r, message)
		}
		return
	}
	if isHTMX(r) {
		d.emptyOK(w)
		return
	}
	d.redirect(w, r, "/runners", FlashSuccess, "Runner "+id+" deleted")
}

// poolRow is a row of the pool list.
type poolRow struct {
	Config   pool.Pool
	Status   *pool.Status
	CanWrite bool
}

type poolsPage struct {
	Rows []poolRow
}

func (d *Dashboard) poolRow(r *http.Request, p pool.Pool) (poolRow, error) {
	status, err := d.deps.PoolMgr.GetStatus(p.Config.Name)
	if err != nil {
		return poolRow{}, fmt.Errorf("failed to count the runners of pool %s: %w", p.Config.Name, err)
	}
	return poolRow{Config: p, Status: status, CanWrite: d.can(r, store.ScopeWrite)}, nil
}

func (d *Dashboard) handlePools(w http.ResponseWriter, r *http.Request) {
	var page poolsPage
	for _, p := range d.deps.PoolMgr.Snapshot() {
		row, err := d.poolRow(r, p)
		if err != nil {
			d.serverError(w, r, err.Error())
			return
		}
		page.Rows = append(page.Rows, row)
	}
	d.render(w, r, http.StatusOK, "pools", "Pools", "pools", page)
}

func (d *Dashboard) handleEnablePool(w http.ResponseWriter, r *http.Request) {
	d.setPool(w, r, d.deps.PoolMgr.Enable, "enable")
}

func (d *Dashboard) handleDisablePool(w http.ResponseWriter, r *http.Request) {
	d.setPool(w, r, d.deps.PoolMgr.Disable, "disable")
}

// setPool enables or disables a pool with change. verb names that in messages.
func (d *Dashboard) setPool(w http.ResponseWriter, r *http.Request, change func(name string) error, verb string) {
	name := mux.Vars(r)["name"]
	notFound := "Pool " + name + " not found"
	if d.deps.PoolMgr.Get(name) == nil {
		if isHTMX(r) {
			d.notFound(w, r, notFound)
			return
		}
		d.redirect(w, r, "/pools", FlashError, notFound)
		return
	}

	if err := change(name); err != nil {
		message := "Failed to " + verb + " pool " + name + ": " + err.Error()
		if isHTMX(r) {
			d.serverError(w, r, message)
			return
		}
		d.redirect(w, r, "/pools", FlashError, message)
		return
	}

	if !isHTMX(r) {
		d.redirect(w, r, "/pools", FlashSuccess, "Pool "+name+" "+verb+"d")
		return
	}
	p := d.deps.PoolMgr.Get(name)
	if p == nil {
		d.notFound(w, r, notFound)
		return
	}
	row, err := d.poolRow(r, *p)
	if err != nil {
		d.serverError(w, r, err.Error())
		return
	}
	d.write(w, r, http.StatusOK, "pools", "pool-row", row)
}

type jobsPage struct {
	Pool  string
	Since string
	Pools []string
	Jobs  []jobRow
}

func (d *Dashboard) handleJobs(w http.ResponseWriter, r *http.Request) {
	page := jobsPage{
		Pool:  r.URL.Query().Get("pool"),
		Since: r.URL.Query().Get("since"),
		Pools: d.poolNames(),
	}
	// Like the API, an invalid since falls back to the default
	since := 24 * time.Hour
	if page.Since != "" {
		if parsed, err := duration.Parse(page.Since); err == nil {
			since = parsed
		}
	}
	jobs, err := d.deps.Store.ListJobs(time.Now().Add(-since), page.Pool)
	if err != nil {
		d.serverError(w, r, err.Error())
		return
	}
	for _, j := range jobs {
		page.Jobs = append(page.Jobs, jobRow{Job: j, RunURL: d.deps.RunURL(j)})
	}
	d.render(w, r, http.StatusOK, "jobs", "Jobs", "jobs", page)
}

type tokensPage struct {
	Tokens    []*store.Token
	Name      string
	Scope     string
	ExpiresIn string
	Error     string
}

func (d *Dashboard) renderTokens(w http.ResponseWriter, r *http.Request, status int, page tokensPage) {
	tokens, err := d.deps.Store.ListTokens()
	if err != nil {
		d.serverError(w, r, err.Error())
		return
	}
	page.Tokens = tokens
	d.render(w, r, status, "tokens", "Tokens", "tokens", page)
}

func (d *Dashboard) handleTokens(w http.ResponseWriter, r *http.Request) {
	d.renderTokens(w, r, http.StatusOK, tokensPage{Scope: store.ScopeRead})
}

type tokenCreatedPage struct {
	Token  *store.Token
	Secret string
}

func (d *Dashboard) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	if !d.parseForm(w, r, maxFormBytes) {
		return
	}
	name := strings.TrimSpace(r.PostForm.Get("name"))
	scopes := r.PostForm["scope"]
	scope := r.PostForm.Get("scope")
	expiresIn := strings.TrimSpace(r.PostForm.Get("expires_in"))
	page := tokensPage{Name: name, Scope: scope, ExpiresIn: expiresIn}
	var lifetime time.Duration
	if expiresIn != "" {
		var err error
		if lifetime, err = duration.ParseLifetime(expiresIn); err != nil {
			page.Error = "Expires in: " + err.Error()
			d.renderTokens(w, r, http.StatusBadRequest, page)
			return
		}
	}
	token, secret, err := d.deps.Store.CreateToken(name, scopes, lifetime)
	if errors.Is(err, store.ErrInvalidScopes) {
		page.Error = err.Error()
		d.renderTokens(w, r, http.StatusBadRequest, page)
		return
	}
	if err != nil {
		d.serverError(w, r, err.Error())
		return
	}
	d.render(w, r, http.StatusOK, "token-created", "Token created", "tokens", tokenCreatedPage{Token: token, Secret: secret})
}

func (d *Dashboard) handleRevokeTokenConfirm(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	tokens, err := d.deps.Store.ListTokens()
	if err != nil {
		d.serverError(w, r, err.Error())
		return
	}
	i := slices.IndexFunc(tokens, func(t *store.Token) bool { return t.ID == id })
	if i < 0 {
		d.notFound(w, r, "Token "+id+" not found")
		return
	}
	label := tokens[i].ID
	if tokens[i].Name != "" {
		label = tokens[i].Name + " (" + tokens[i].ID + ")"
	}
	d.render(w, r, http.StatusOK, "confirm", "Revoke token", "tokens", confirmPage{
		Message: "Revoke token " + label + "? Anything that uses it stops working.",
		Action:  "/tokens/" + id + "/revoke",
		Button:  "Revoke token",
		Back:    "/tokens",
	})
}

func (d *Dashboard) handleRevokeToken(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	found, err := d.deps.Store.RevokeToken(id)
	message := "Token " + id + " not found"
	if err != nil {
		message = "Failed to revoke token " + id + ": " + err.Error()
	}
	switch {
	case err != nil && isHTMX(r):
		d.serverError(w, r, message)
	case !found && isHTMX(r):
		d.notFound(w, r, message)
	case err != nil, !found:
		d.redirect(w, r, "/tokens", FlashError, message)
	case isHTMX(r):
		d.emptyOK(w)
	default:
		d.redirect(w, r, "/tokens", FlashSuccess, "Token revoked")
	}
}

// configFormats are the formats that config.Parse reads.
var configFormats = []string{"yaml", "toml", "json"}

type configPage struct {
	Formats []string
	Format  string
	Config  string
	Checked bool
	Errors  []string
}

func (d *Dashboard) handleConfig(w http.ResponseWriter, r *http.Request) {
	d.render(w, r, http.StatusOK, "config", "Configuration check", "config", configPage{Formats: configFormats, Format: "yaml"})
}

func (d *Dashboard) handleCheckConfig(w http.ResponseWriter, r *http.Request) {
	if !d.parseForm(w, r, maxConfigBytes) {
		return
	}
	page := configPage{
		Formats: configFormats,
		Format:  r.PostForm.Get("format"),
		Config:  r.PostForm.Get("config"),
		Checked: true,
	}
	err := d.checks.run(r.Context(), []byte(page.Config), page.Format)
	status := http.StatusOK
	switch {
	case errors.Is(err, config.ErrUnsupportedFormat):
		status = http.StatusBadRequest
	case errors.Is(err, errBusy):
		status = http.StatusServiceUnavailable
	}
	var mismatch *config.CheckError
	if errors.As(err, &mismatch) {
		page.Errors = mismatch.Problems
	} else if err != nil {
		page.Errors = []string{err.Error()}
	}
	d.render(w, r, status, "config", "Configuration check", "config", page)
}

type signInPage struct {
	Error string
}

func (d *Dashboard) handleSignInForm(w http.ResponseWriter, r *http.Request) {
	d.render(w, r, http.StatusOK, "signin", "Sign in", "signin", signInPage{})
}

func (d *Dashboard) handleSignIn(w http.ResponseWriter, r *http.Request) {
	if !d.parseForm(w, r, maxFormBytes) {
		return
	}
	secret := strings.TrimSpace(r.PostForm.Get("token"))
	if secret == "" {
		d.render(w, r, http.StatusOK, "signin", "Sign in", "signin", signInPage{Error: "Enter an API token."})
		return
	}
	token, err := d.deps.Store.FindToken(secret)
	if err != nil {
		d.deps.Log.Error().Err(err).Msg("Failed to check API token")
		d.serverError(w, r, "Failed to check the token")
		return
	}
	if token == nil {
		d.render(w, r, http.StatusOK, "signin", "Sign in", "signin", signInPage{Error: "This token is unknown, revoked or expired."})
		return
	}
	http.SetCookie(w, d.sessionCookie(secret, 0))
	name := token.Name
	if name == "" {
		name = token.ID
	}
	d.redirect(w, r, "/", FlashSuccess, "Signed in with token "+name)
}

func (d *Dashboard) handleSignOut(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, d.sessionCookie("", -1))
	d.redirect(w, r, "/signin", FlashSuccess, "Signed out")
}
