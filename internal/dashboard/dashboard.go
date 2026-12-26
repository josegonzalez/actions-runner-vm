// Package dashboard serves the web dashboard on the API's listener. It shows
// and changes what the API does, and follows the API's authentication mode and
// token scopes.
package dashboard

import (
	"context"
	"crypto/rand"
	"embed"
	"fmt"
	"io/fs"
	"net/http"
	"strings"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/usage"
)

//go:embed templates static
var files embed.FS

// ScopePublic marks a route that never needs a token. The other scopes are in
// the store package.
const ScopePublic = "public"

// FollowLogsPath is the route of a runner's logs page, which follows them
// with follow=1.
const FollowLogsPath = "/runners/{id}/logs"

// Deps are what the dashboard reads and changes.
type Deps struct {
	PoolMgr    *pool.Manager
	Store      *store.Store
	Dispatcher *dispatcher.Dispatcher
	// Closing ends when the server shuts down
	Closing context.Context
	// RunnerMgr returns the runner manager to use
	RunnerMgr func() *runner.Manager
	// DeleteWait returns how long to wait until a runner is deleted
	DeleteWait func() time.Duration
	// Mode returns the current api.auth.mode
	Mode func() string
	// TLS reports whether the server serves HTTPS
	TLS func() bool
	// CheckHost returns why a request without a session is rejected because of
	// the name in its Host header, or "" if it is not
	CheckHost func(*http.Request) string
	// Disconnected returns the names of the providers that do not answer
	Disconnected func() []string
	Usage        *usage.Reporter
	// RunURL returns the address of a job's run at its provider, or "" if there
	// is none
	RunURL func(*store.Job) string
	Log    *logging.Logger
}

// Dashboard serves the dashboard's pages and assets.
type Dashboard struct {
	deps     Deps
	pages    *renderer
	flashKey []byte
	static   http.Handler
	checks   *configChecks
}

// New returns a dashboard. Its flash messages are signed with a key that is
// made here, so they do not survive a restart.
func New(deps Deps) (*Dashboard, error) {
	templates, err := fs.Sub(files, "templates")
	if err != nil {
		return nil, err
	}
	pages, err := newRenderer(templates)
	if err != nil {
		return nil, err
	}
	static, err := fs.Sub(files, "static")
	if err != nil {
		return nil, err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("failed to make the flash key: %w", err)
	}
	return &Dashboard{
		deps:     deps,
		pages:    pages,
		flashKey: key,
		static:   http.StripPrefix("/static/", noDirectories(http.FileServerFS(static))),
		checks:   newConfigChecks(),
	}, nil
}

// noDirectories answers 404 for directories, so their contents are not listed.
func noDirectories(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "" || strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Route is a dashboard route.
type Route struct {
	Method string
	Path   string
	Scope  string
	// Prefix matches every path that starts with Path
	Prefix  bool
	Handler http.HandlerFunc
}

// Routes returns every dashboard route.
func (d *Dashboard) Routes() []Route {
	return []Route{
		{Method: http.MethodGet, Path: "/", Scope: store.ScopeRead, Handler: d.handleOverview},
		{Method: http.MethodPost, Path: "/pause", Scope: store.ScopeWrite, Handler: d.handlePause},
		{Method: http.MethodPost, Path: "/resume", Scope: store.ScopeWrite, Handler: d.handleResume},
		{Method: http.MethodGet, Path: "/runners", Scope: store.ScopeRead, Handler: d.handleRunners},
		{Method: http.MethodGet, Path: "/runners/{id}", Scope: store.ScopeRead, Handler: d.handleRunner},
		{Method: http.MethodGet, Path: FollowLogsPath, Scope: store.ScopeRead, Handler: d.handleRunnerLogs},
		{Method: http.MethodGet, Path: "/runners/{id}/delete", Scope: store.ScopeWrite, Handler: d.handleDeleteRunnerConfirm},
		{Method: http.MethodPost, Path: "/runners/{id}/delete", Scope: store.ScopeWrite, Handler: d.handleDeleteRunner},
		{Method: http.MethodGet, Path: "/pools", Scope: store.ScopeRead, Handler: d.handlePools},
		{Method: http.MethodPost, Path: "/pools/{name}/enable", Scope: store.ScopeWrite, Handler: d.handleEnablePool},
		{Method: http.MethodPost, Path: "/pools/{name}/disable", Scope: store.ScopeWrite, Handler: d.handleDisablePool},
		{Method: http.MethodGet, Path: "/jobs", Scope: store.ScopeRead, Handler: d.handleJobs},
		{Method: http.MethodGet, Path: "/usage", Scope: store.ScopeRead, Handler: d.handleUsage},
		{Method: http.MethodGet, Path: "/tokens", Scope: store.ScopeAdmin, Handler: d.handleTokens},
		{Method: http.MethodPost, Path: "/tokens", Scope: store.ScopeAdmin, Handler: d.handleCreateToken},
		{Method: http.MethodGet, Path: "/tokens/{id}/revoke", Scope: store.ScopeAdmin, Handler: d.handleRevokeTokenConfirm},
		{Method: http.MethodPost, Path: "/tokens/{id}/revoke", Scope: store.ScopeAdmin, Handler: d.handleRevokeToken},
		{Method: http.MethodGet, Path: "/config", Scope: store.ScopeRead, Handler: d.handleConfig},
		{Method: http.MethodPost, Path: "/config", Scope: store.ScopeRead, Handler: d.handleCheckConfig},
		{Method: http.MethodGet, Path: "/signin", Scope: ScopePublic, Handler: d.handleSignInForm},
		{Method: http.MethodPost, Path: "/signin", Scope: ScopePublic, Handler: d.handleSignIn},
		{Method: http.MethodPost, Path: "/signout", Scope: ScopePublic, Handler: d.handleSignOut},
		{Method: http.MethodGet, Path: "/static/", Scope: ScopePublic, Prefix: true, Handler: d.static.ServeHTTP},
	}
}

func (d *Dashboard) flasher() *Flasher {
	return NewFlasher(d.flashKey, d.deps.TLS())
}

func (d *Dashboard) headers() PageHeaders {
	return PageHeaders{Secure: d.deps.TLS()}
}
