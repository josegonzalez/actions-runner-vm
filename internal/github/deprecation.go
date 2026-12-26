package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/go-github/v60/github"
)

const (
	// versionCheckInterval is how often GitHub is asked about the runner version.
	versionCheckInterval = 24 * time.Hour
	// versionWarningPeriod is how long before the end of a version arvm warns.
	versionWarningPeriod = 14 * 24 * time.Hour
)

// maxLoggedError limits the length of an error, which can have text from GitHub.
const maxLoggedError = 500

// errNoVersionDates means that GitHub answered with status 404. Either it does not
// offer the dates, such as GitHub Enterprise Server, or the app may not see them.
var errNoVersionDates = errors.New("GitHub has no dates for this version of the Actions runner")

// runnerVersionEnd returns when GitHub stops accepting a version of the Actions
// runner, for registration or for jobs, whichever is first. It is zero if no end
// is known. With an error, the time can still be set, from the other date.
func (c *Client) runnerVersionEnd(ctx context.Context, version string) (time.Time, error) {
	var scope string
	if org := c.GetOrg(); org != "" {
		scope = "orgs/" + org
	} else if owner, repo := c.GetRepo(); owner != "" {
		scope = "repos/" + owner + "/" + repo
	} else {
		return time.Time{}, errors.New("invalid scope configuration")
	}

	var dates struct {
		Registration *string `json:"registration_deprecates_at"`
		Runtime      *string `json:"runtime_deprecates_at"`
	}
	path := scope + "/actions/runners/deprecations/" + version
	if err := c.get(path, func(api *github.Client) error {
		req, err := api.NewRequest(http.MethodGet, path, nil)
		if err != nil {
			return err
		}
		_, err = api.Do(ctx, req, &dates)
		return err
	}); err != nil {
		var refused *github.ErrorResponse
		if errors.As(err, &refused) && refused.Response.StatusCode == http.StatusNotFound {
			return time.Time{}, errNoVersionDates
		}
		return time.Time{}, err
	}

	var end time.Time
	var errs []error
	for _, d := range []struct {
		name  string
		value *string
	}{
		{"registration_deprecates_at", dates.Registration},
		{"runtime_deprecates_at", dates.Runtime},
	} {
		if d.value == nil {
			continue
		}
		date, err := time.Parse(time.RFC3339, *d.value)
		if err != nil {
			errs = append(errs, fmt.Errorf("unexpected answer from GitHub: %s is not a date", d.name))
			continue
		}
		if !date.IsZero() && (end.IsZero() || date.Before(end)) {
			end = date
		}
	}
	return end, errors.Join(errs...)
}

// WatchRunnerVersion logs when GitHub stops accepting a version of the Actions
// runner, now and once a day, from two weeks before. It returns when ctx is done,
// or after a 404.
func (c *Client) WatchRunnerVersion(ctx context.Context, version string) {
	ticker := time.NewTicker(versionCheckInterval)
	defer ticker.Stop()
	for {
		end, err := c.runnerVersionEnd(ctx, version)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errNoVersionDates) {
			c.logNoVersionDates(version)
			return
		}
		if err != nil {
			c.log.Warn().Str("error", shorten(err.Error(), maxLoggedError)).Str("version", version).
				Msg("Failed to ask GitHub how long it accepts this version of the Actions runner")
		}
		c.logVersionEnd(version, end)

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (c *Client) logNoVersionDates(version string) {
	host := strings.ToLower(c.client.BaseURL.Hostname())
	if host == "api.github.com" || strings.HasSuffix(host, ".ghe.com") {
		c.log.Warn().Msgf("GitHub does not say how long it accepts Actions runner %s, so arvm cannot warn before that ends. "+
			"The GitHub App may lack a permission or access to github.scope. arvm asks again after a restart", version)
		return
	}
	c.log.Info().Msgf("This GitHub server does not say how long it accepts Actions runner %s, so arvm cannot warn before that ends", version)
}

// shorten cuts s off after limit bytes, without splitting a character.
func shorten(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return strings.ToValidUTF8(s[:limit], "") + "..."
}

func (c *Client) logVersionEnd(version string, end time.Time) {
	const advice = "Update arvm, or global.runner_version if you set it"
	now, date := time.Now(), end.UTC().Format(time.DateOnly)
	switch {
	case end.IsZero() || end.After(now.Add(versionWarningPeriod)):
	case end.After(now):
		c.log.Warn().Msgf("GitHub stops accepting Actions runner %s on %s. %s", version, date, advice)
	default:
		c.log.Error().Msgf("GitHub no longer accepts Actions runner %s since %s. %s", version, date, advice)
	}
}
