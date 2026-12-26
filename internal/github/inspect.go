package github

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/actions/scaleset"
	"github.com/bradleyfalzon/ghinstallation/v2"
	"github.com/google/go-github/v60/github"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
)

// VersionWarningPeriod is how long before the end of a version arvm warns.
const VersionWarningPeriod = versionWarningPeriod

var (
	// ErrPrivateKey means that the private key of the app was read, but is not one.
	ErrPrivateKey = errors.New("not a private key in PEM format")
	// ErrNoVersionDates means that GitHub does not say how long it accepts a version
	// of the Actions runner.
	ErrNoVersionDates = errNoVersionDates
)

// Inspector reads how the GitHub App and its scope are set up. It changes nothing
// on GitHub, which only issues tokens for the requests.
type Inspector struct {
	client *Client
	app    *github.Client // Signs in as the app itself
}

// NewInspector returns an inspector that connects like the client of NewClient. It
// sends no request. The error wraps ErrPrivateKey, or the one of reading the key.
func NewInspector(cfg config.GitHubConfig, log *logging.Logger) (*Inspector, error) {
	key, err := readPrivateKey(cfg)
	if err != nil {
		return nil, err
	}
	m := metrics.New()
	rest, scaleSets := httpClients()
	var apiURL *url.URL
	if cfg.APIURL != "" {
		if apiURL, err = cfg.ParseAPIURL(); err != nil {
			return nil, err
		}
	}
	transport, err := ghinstallation.NewAppsTransport(&redirectTransport{apiURL: apiURL, next: &limitedTransport{
		next:    &instrumentedTransport{next: rest.Transport, metrics: m},
		applies: func(*http.Request) bool { return true },
	}}, cfg.AppID, key)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrPrivateKey, err)
	}
	client, err := newClient(cfg, rest, scaleSets, m, log)
	if err != nil {
		return nil, err
	}

	app := github.NewClient(&http.Client{Transport: transport, Timeout: rest.Timeout})
	app.BaseURL = client.client.BaseURL
	return &Inspector{client: client, app: app}, nil
}

// Installation describes an installation of the app.
type Installation struct {
	ID        int64
	Account   string
	IsUser    bool // Whether the account is a user and not an organization
	Suspended bool
	// Administration and SelfHostedRunners are the permissions "read" or "write"
	// for repositories and for organizations. They are empty without access.
	Administration    string
	SelfHostedRunners string
}

func toInstallation(i *github.Installation) (*Installation, error) {
	if i.GetID() == 0 || i.GetAccount().GetLogin() == "" {
		return nil, errors.New("unexpected answer from GitHub: an installation without an ID or account")
	}
	return &Installation{
		ID:                i.GetID(),
		Account:           i.GetAccount().GetLogin(),
		IsUser:            i.GetAccount().GetType() == "User",
		Suspended:         i.SuspendedAt != nil,
		Administration:    i.GetPermissions().GetAdministration(),
		SelfHostedRunners: i.GetPermissions().GetOrganizationSelfHostedRunners(),
	}, nil
}

// Installation returns the configured installation.
func (i *Inspector) Installation(ctx context.Context) (*Installation, error) {
	installation, _, err := i.app.Apps.GetInstallation(ctx, i.client.installationID)
	if err != nil {
		return nil, hideDetails(err)
	}
	return toInstallation(installation)
}

// RepositoryInstallation returns the installation that has access to the
// repository of the scope. The status of the error is 404 if there is none.
func (i *Inspector) RepositoryInstallation(ctx context.Context) (*Installation, error) {
	owner, repo := i.client.GetRepo()
	installation, _, err := i.app.Apps.FindRepositoryInstallation(ctx, owner, repo)
	if err != nil {
		return nil, hideDetails(err)
	}
	return toInstallation(installation)
}

// RepositoryIsPublic reports whether everyone can see the repository of the scope.
func (i *Inspector) RepositoryIsPublic(ctx context.Context) (bool, error) {
	owner, repo := i.client.GetRepo()
	var r *github.Repository
	if err := i.client.get("repos/"+owner+"/"+repo, func(api *github.Client) (err error) {
		r, _, err = api.Repositories.Get(ctx, owner, repo)
		return err
	}); err != nil {
		return false, err
	}
	if r.Visibility == nil && r.Private == nil {
		return false, errors.New("unexpected answer from GitHub: a repository without a visibility")
	}
	if r.Visibility == nil {
		return !r.GetPrivate(), nil
	}
	return r.GetVisibility() == "public", nil
}

// ApprovalPolicy returns which contributors need an approval before the workflows
// of their pull requests from forks run in the repository of the scope.
func (i *Inspector) ApprovalPolicy(ctx context.Context) (string, error) {
	owner, repo := i.client.GetRepo()
	var answer struct {
		Policy string `json:"approval_policy"`
	}
	path := fmt.Sprintf("repos/%s/%s/actions/permissions/fork-pr-contributor-approval", owner, repo)
	if err := i.client.get(path, func(api *github.Client) error {
		req, err := api.NewRequest(http.MethodGet, path, nil)
		if err != nil {
			return err
		}
		_, err = api.Do(ctx, req, &answer)
		return err
	}); err != nil {
		return "", err
	}
	if answer.Policy == "" {
		return "", errors.New("unexpected answer from GitHub: no approval policy")
	}
	return answer.Policy, nil
}

// maxGroupPages limits how many runner groups are read to find the default one.
const maxGroupPages = 10

// DefaultGroupIsPublic reports whether public repositories can use the default
// runner group of the scope's organization, which has arvm's scale sets.
func (i *Inspector) DefaultGroupIsPublic(ctx context.Context) (bool, error) {
	opts := &github.ListOrgRunnerGroupOptions{ListOptions: github.ListOptions{PerPage: 100}}
	for range maxGroupPages {
		var groups *github.RunnerGroups
		var resp *github.Response
		if err := i.client.get("orgs/"+i.client.GetOrg()+"/actions/runner-groups", func(api *github.Client) (err error) {
			groups, resp, err = api.Actions.ListOrganizationRunnerGroups(ctx, i.client.GetOrg(), opts)
			return err
		}); err != nil {
			return false, err
		}
		for _, g := range groups.RunnerGroups {
			if g.GetDefault() && g.AllowsPublicRepositories != nil {
				return g.GetAllowsPublicRepositories(), nil
			}
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return false, errors.New("unexpected answer from GitHub: no default runner group")
}

// RunnerVersionEnd returns when GitHub stops accepting a version of the Actions
// runner. The time is zero if no end is known. With an error other than
// ErrNoVersionDates, it can still be set.
func (i *Inspector) RunnerVersionEnd(ctx context.Context, version string) (time.Time, error) {
	return i.client.runnerVersionEnd(ctx, version)
}

// UnusedScaleSets returns arvm's scale sets that no group uses.
func (i *Inspector) UnusedScaleSets(ctx context.Context, groups []pool.Group) ([]ScaleSet, error) {
	return UnusedScaleSets(ctx, i.client.ScaleSets(), i.client.cfg.ScaleSetPrefix, groups)
}

// Refusal is an answer of GitHub with an error status.
type Refusal struct {
	Status  int
	Message string    // From GitHub, can be empty
	Date    time.Time // GitHub's clock, zero if unknown
	Limited bool      // Whether it is about the rate of requests
}

// AsRefusal returns the answer that led to an error, if there was one.
func AsRefusal(err error) (Refusal, bool) {
	var (
		refused *github.ErrorResponse
		limit   *github.RateLimitError
		abuse   *github.AbuseRateLimitError
		token   *ghinstallation.HTTPError
		sets    *scaleset.RateLimitError
	)
	switch {
	case errors.As(err, &refused):
		return refusal(refused.Response, refused.Message, refused.Response.StatusCode == http.StatusTooManyRequests), true
	case errors.As(err, &limit):
		return refusal(limit.Response, limit.Message, true), true
	case errors.As(err, &abuse):
		return refusal(abuse.Response, abuse.Message, true), true
	case errors.As(err, &token) && token.Response != nil:
		return refusal(token.Response, "", token.Response.StatusCode == http.StatusTooManyRequests), true
	case errors.As(err, &sets):
		return Refusal{Status: sets.StatusCode, Limited: true}, true
	}
	return Refusal{}, false
}

func refusal(resp *http.Response, message string, limited bool) Refusal {
	date, _ := http.ParseTime(resp.Header.Get("Date"))
	return Refusal{
		Status: resp.StatusCode, Date: date, Limited: limited,
		Message: cmp.Or(message, http.StatusText(resp.StatusCode)),
	}
}
