// Package github provides GitHub API integration.
package github

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/actions/scaleset"
	"github.com/bradleyfalzon/ghinstallation/v2"
	"github.com/google/go-github/v60/github"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
	"github.com/josegonzalez/actions-runner-vm/pkg/version"
)

// restTimeout limits each request to the REST API, including a new token for it.
const restTimeout = time.Minute

// Client wraps the GitHub API client.
type Client struct {
	client         *github.Client // Use rest for requests
	scaleSets      scaleSetCalls
	cfg            config.GitHubConfig
	log            *logging.Logger
	installationID int64
	removeTimeout  time.Duration // Limits RemoveUnlessBusy, including retries
	runnerRequests *rateLimit    // For requests about runners with scaleSets
}

// httpClients returns the HTTP clients for the REST API and for scale sets.
func httpClients() (rest, scaleSets *http.Client) {
	restTransport := scaleset.DefaultTransport()
	rest = &http.Client{Transport: restTransport, Timeout: restTimeout}
	scaleSets = scaleset.NewHTTPClient(scaleset.HTTPClientConfig{})

	// Requests share an HTTP/2 connection, and one that reaches its time limit
	// does not close it. Without pings, retries would use a dead connection again.
	// A release of the scale set client with this change makes it unnecessary here:
	// https://github.com/actions/scaleset/pull/142
	for _, t := range []*http.Transport{restTransport, scaleSets.Transport.(*http.Transport)} {
		t.HTTP2 = &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 10 * time.Second}
	}
	return rest, scaleSets
}

// NewClient creates a new GitHub client. Its requests are counted in m.
func NewClient(cfg config.GitHubConfig, m *metrics.Metrics, log *logging.Logger) (*Client, error) {
	rest, scaleSets := httpClients()
	return newClient(cfg, rest, scaleSets, m, log)
}

// newClient creates a GitHub client that sends its requests with the transports
// and time limits of rest and scaleSetHTTP.
func newClient(cfg config.GitHubConfig, rest, scaleSetHTTP *http.Client, m *metrics.Metrics, log *logging.Logger) (*Client, error) {
	var privateKey []byte
	var err error

	if cfg.PrivateKey != "" {
		privateKey = []byte(cfg.PrivateKey)
	} else if cfg.PrivateKeyPath != "" {
		privateKey, err = os.ReadFile(cfg.PrivateKeyPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read private key: %w", err)
		}
	} else {
		return nil, fmt.Errorf("private key is required")
	}

	var apiURL *url.URL
	if cfg.APIURL != "" {
		apiURL, err = cfg.ParseAPIURL()
		if err != nil {
			return nil, err
		}
	}

	// Below the transport that adds the token, so that the limit covers the request
	// for the token too. That one does not follow redirects.
	restTransport := &redirectTransport{apiURL: apiURL, next: &limitedTransport{
		next:    &instrumentedTransport{next: rest.Transport, metrics: m},
		applies: func(*http.Request) bool { return true },
	}}
	transport, err := ghinstallation.New(restTransport, cfg.AppID, cfg.InstallationID, privateKey)
	if err != nil {
		return nil, fmt.Errorf("failed to create GitHub transport: %w", err)
	}

	httpClient := &http.Client{Transport: transport, Timeout: rest.Timeout}

	var ghClient *github.Client
	if apiURL != nil {
		// The client only recognizes api.github.com in lowercase, as it is here
		ghClient, err = github.NewClient(httpClient).WithEnterpriseURLs(apiURL.String(), apiURL.String())
		if err != nil {
			return nil, fmt.Errorf("failed to create enterprise GitHub client: %w", err)
		}
		// Request installation tokens from the same API as the calls that use them
		transport.BaseURL = ghClient.BaseURL.String()
	} else {
		ghClient = github.NewClient(httpClient)
	}

	scopeURL, err := configURL(cfg)
	if err != nil {
		return nil, err
	}
	scaleSets, err := scaleset.NewClientWithGitHubApp(scaleset.ClientWithGitHubAppConfig{
		GitHubConfigURL: scopeURL,
		GitHubAppAuth: scaleset.GitHubAppAuth{
			ClientID:       strconv.FormatInt(cfg.AppID, 10),
			InstallationID: cfg.InstallationID,
			PrivateKey:     string(privateKey),
		},
		SystemInfo: scaleset.SystemInfo{
			System:    "arvm",
			Version:   version.Version,
			CommitSHA: version.Commit,
		},
	}, scaleset.WithHTTPClient(&http.Client{
		Transport: &redirectTransport{apiURL: apiURL, next: &limitedTransport{
			next:    &instrumentedTransport{next: scaleSetHTTP.Transport, metrics: m},
			applies: asksForToken,
		}},
		Timeout: scaleSetHTTP.Timeout,
	}), scaleset.WithRetry(retryConfig()))
	if err != nil {
		return nil, fmt.Errorf("failed to create scale set client: %w", err)
	}

	return &Client{
		client:         ghClient,
		scaleSets:      scaleSetCalls{scaleSets},
		cfg:            cfg,
		log:            log,
		installationID: cfg.InstallationID,
		removeTimeout:  10 * time.Second,
		runnerRequests: newRateLimit("existing runners", log),
	}, nil
}

// maxRESTAnswer limits how much of an answer of the REST API is read.
const maxRESTAnswer = 1 << 20

// limitedTransport cuts off answers after maxRESTAnswer, for requests that the
// limit applies to and for every answer without success.
type limitedTransport struct {
	next    http.RoundTripper
	applies func(*http.Request) bool
}

func (t *limitedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	applies := t.applies(r)
	resp, err := t.next.RoundTrip(r)
	if resp != nil && resp.Body != nil && (applies || resp.StatusCode/100 != 2) {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.LimitReader(resp.Body, maxRESTAnswer), resp.Body}
	}
	return resp, err
}

// asksForToken reports whether the scale set client sends a request to the REST
// API, which it only asks for tokens. Its other answers, such as messages, have
// no limit, since they can have many jobs.
func asksForToken(r *http.Request) bool {
	// After a redirect, the first request says what the answer is
	for r.Response != nil && r.Response.Request != nil {
		r = r.Response.Request
	}
	switch endpointName(r) {
	case "access_token", "registration_token", "runner_registration":
		return true
	}
	return false
}

var errRefusedRedirect = errors.New("refused a redirect")

// redirectTransport refuses redirects to another server, since requests have
// tokens. http.Client itself only removes them for some servers. The errors of
// its own check would contain the whole address, which can have secrets. It also
// refuses addresses with a user or a password, which GitHub has no reason to use.
type redirectTransport struct {
	next   http.RoundTripper
	apiURL *url.URL // Can be nil
}

func (t *redirectTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(r)
	if err != nil {
		return resp, err
	}
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
	default:
		return resp, nil
	}
	location := resp.Header.Get("Location")
	if location == "" {
		return resp, nil // http.Client does not follow it
	}
	to, err := r.URL.Parse(location)
	if err == nil && to.User == nil && t.sameServer(r.URL, to) {
		if strings.ContainsAny(to.RawQuery, ` "`) {
			// An error could not tell where the address ends
			to.RawQuery = strings.NewReplacer(" ", "%20", `"`, "%22").Replace(to.RawQuery)
			resp.Header.Set("Location", to.String())
		}
		return resp, nil
	}
	_ = resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("%w to an invalid address", errRefusedRedirect)
	}
	server := to.Scheme + "://" + to.Host
	if t.sameServer(r.URL, to) {
		return nil, fmt.Errorf("%w to an address with a user or password: %q", errRefusedRedirect, server)
	}
	return nil, fmt.Errorf("%w to another server: %q", errRefusedRedirect, server)
}

// sameServer reports whether a redirect stays on the same server. From http to
// https, the port can change to the default one or the one of the API.
func (t *redirectTransport) sameServer(from, to *url.URL) bool {
	if !sameHost(from.Hostname(), to.Hostname()) {
		return false
	}
	if from.Scheme == to.Scheme {
		return port(from) == port(to)
	}
	return from.Scheme == "http" && to.Scheme == "https" &&
		(port(to) == "443" || t.apiURL != nil && port(to) == port(t.apiURL))
}

// sameHost compares host names without regard to case, but only in ASCII. Some
// other letters count as the same without being the same host.
func sameHost(a, b string) bool {
	return a == b || isASCII(a) && isASCII(b) && strings.EqualFold(a, b)
}

func isASCII(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r > unicode.MaxASCII })
}

// port returns the port of a URL, also if it is the default one.
func port(u *url.URL) string {
	if u.Port() == "" && u.Scheme == "https" {
		return "443"
	}
	if u.Port() == "" && u.Scheme == "http" {
		return "80"
	}
	return u.Port()
}

// GetOrg returns the organization name if scope is organization.
func (c *Client) GetOrg() string {
	if c.cfg.Scope.Type == "organization" {
		return c.cfg.Scope.Name
	}
	return ""
}

// GetRepo returns the owner/repo if scope is repository.
func (c *Client) GetRepo() (owner, repo string) {
	if c.cfg.Scope.Type == "repository" {
		// Parse owner/repo format
		for i, ch := range c.cfg.Scope.Name {
			if ch == '/' {
				return c.cfg.Scope.Name[:i], c.cfg.Scope.Name[i+1:]
			}
		}
	}
	return "", ""
}

// CreateRunnerRegistrationToken creates a registration token for runners.
func (c *Client) CreateRunnerRegistrationToken(ctx context.Context) (string, error) {
	if org := c.GetOrg(); org != "" {
		var token *github.RegistrationToken
		if err := c.rest(func(api *github.Client) (err error) {
			token, _, err = api.Actions.CreateOrganizationRegistrationToken(ctx, org)
			return err
		}); err != nil {
			return "", fmt.Errorf("failed to create org registration token: %w", err)
		}
		return token.GetToken(), nil
	}

	owner, repo := c.GetRepo()
	if owner != "" {
		var token *github.RegistrationToken
		if err := c.rest(func(api *github.Client) (err error) {
			token, _, err = api.Actions.CreateRegistrationToken(ctx, owner, repo)
			return err
		}); err != nil {
			return "", fmt.Errorf("failed to create repo registration token: %w", err)
		}
		return token.GetToken(), nil
	}

	return "", fmt.Errorf("invalid scope configuration")
}

// RemoveRunner removes a runner by ID with the REST API, which does not document
// how it answers for a runner that has a job. Use RemoveUnlessBusy for runners
// that may have one.
func (c *Client) RemoveRunner(ctx context.Context, runnerID int64) error {
	if org := c.GetOrg(); org != "" {
		return c.rest(func(api *github.Client) error {
			_, err := api.Actions.RemoveOrganizationRunner(ctx, org, runnerID)
			return err
		})
	}

	owner, repo := c.GetRepo()
	if owner != "" {
		return c.rest(func(api *github.Client) error {
			_, err := api.Actions.RemoveRunner(ctx, owner, repo, runnerID)
			return err
		})
	}

	return fmt.Errorf("invalid scope configuration")
}

// ListRunners lists all runners.
func (c *Client) ListRunners(ctx context.Context) ([]*github.Runner, error) {
	var allRunners []*github.Runner

	opts := &github.ListOptions{PerPage: 100}

	for {
		var runners *github.Runners
		var resp *github.Response
		if err := c.rest(func(api *github.Client) (err error) {
			if org := c.GetOrg(); org != "" {
				runners, resp, err = api.Actions.ListOrganizationRunners(ctx, org, opts)
			} else {
				owner, repo := c.GetRepo()
				runners, resp, err = api.Actions.ListRunners(ctx, owner, repo, opts)
			}
			return err
		}); err != nil {
			return nil, err
		}

		allRunners = append(allRunners, runners.Runners...)

		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}

	return allRunners, nil
}

// GetRunner gets a runner by ID.
func (c *Client) GetRunner(ctx context.Context, runnerID int64) (runner *github.Runner, err error) {
	err = c.rest(func(api *github.Client) (err error) {
		if org := c.GetOrg(); org != "" {
			runner, _, err = api.Actions.GetOrganizationRunner(ctx, org, runnerID)
			return err
		}
		owner, repo := c.GetRepo()
		runner, _, err = api.Actions.GetRunner(ctx, owner, repo, runnerID)
		return err
	})
	return runner, err
}

// findRunner returns the runner with a name, or nil if there is none.
func (c *Client) findRunner(ctx context.Context, name string) (runner *scaleset.RunnerReference, err error) {
	err = c.runnerRequests.do(func() (err error) {
		runner, err = c.scaleSets.GetRunnerByName(ctx, name)
		return err
	})
	if err == nil && runner != nil && runner.ID <= 0 {
		return nil, errors.New("unexpected answer from GitHub: a runner without an ID")
	}
	return runner, err
}

// RunnerExists reports whether GitHub has a runner with this name.
func (c *Client) RunnerExists(ctx context.Context, name string) (bool, error) {
	runner, err := c.findRunner(ctx, name)
	if err != nil {
		return false, markUnavailable(err)
	}
	return runner != nil, nil
}

// RemoveUnlessBusy removes a runner, which GitHub refuses while the runner has a
// job. It looks up the name first, since after a change of scope the ID can
// belong to another runner. With an error, the runner may have a job.
func (c *Client) RemoveUnlessBusy(ctx context.Context, name string, id int64) (types.Removal, error) {
	ctx, cancel := context.WithTimeout(ctx, c.removeTimeout)
	defer cancel()

	type result struct {
		answer types.Removal
		err    error
	}
	done := make(chan result, 1)
	go func() {
		answer, err := c.removeUnlessBusy(ctx, name, id)
		done <- result{answer, err}
	}()
	select {
	case r := <-done:
		return r.answer, r.err
	case <-ctx.Done():
		// The client does not watch ctx while another request renews its token
		return "", fmt.Errorf("failed to remove runner %s: %w", name, markUnavailable(ctx.Err()))
	}
}

func (c *Client) removeUnlessBusy(ctx context.Context, name string, id int64) (types.Removal, error) {
	runner, err := c.findRunner(ctx, name)
	if err != nil {
		return "", fmt.Errorf("failed to look up runner %s: %w", name, markUnavailable(err))
	}
	if runner == nil || int64(runner.ID) != id {
		return types.RemovalUnknown, nil
	}

	err = c.runnerRequests.do(func() error { return c.scaleSets.RemoveRunner(ctx, id) })
	switch {
	case err == nil:
		return types.RemovalDone, nil
	case errors.Is(err, scaleset.JobStillRunningError):
		return types.RemovalHasJob, nil
	case errors.Is(err, scaleset.RunnerNotFoundError):
		return types.RemovalUnknown, nil
	}
	return "", fmt.Errorf("failed to remove runner %s: %w", name, markUnavailable(err))
}

// markUnavailable adds types.ErrProviderUnavailable to errors that requests for
// other runners would get too: timeouts, connection and authentication errors,
// and rate limits.
func markUnavailable(err error) error {
	var connection *url.Error
	var limit *scaleset.RateLimitError
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &connection) || errors.As(err, &limit) ||
		errors.Is(err, scaleset.UnauthorizedError) ||
		// The client has no error of its own for this status
		strings.Contains(err.Error(), `status="403 `) {
		return fmt.Errorf("%w: %w", types.ErrProviderUnavailable, err)
	}
	return err
}

// configURL returns the address of the organization or repository that runners
// are registered to.
func configURL(cfg config.GitHubConfig) (string, error) {
	web, err := webURL(cfg)
	if err != nil {
		return "", err
	}
	return web.String() + "/" + cfg.Scope.Name, nil
}

// webURL returns the address of the server's website, without a path or
// credentials.
func webURL(cfg config.GitHubConfig) (*url.URL, error) {
	server, err := cfg.Server()
	if err != nil {
		return nil, err
	}
	scheme := "https"
	if cfg.APIURL != "" {
		u, err := cfg.ParseAPIURL()
		if err != nil {
			return nil, err
		}
		scheme = u.Scheme
	}
	return &url.URL{Scheme: scheme, Host: server}, nil
}
