package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/go-github/v60/github"
)

const (
	// limitsInterval is how often GitHub is asked for the limits of requests.
	limitsInterval = time.Minute
	// limitsTimeout limits each of these requests, including a new token for it.
	limitsTimeout = 10 * time.Second
)

// errNoLimits means that GitHub answered with status 404, as GitHub Enterprise Server
// does without rate limits.
var errNoLimits = errors.New("GitHub has no rate limits")

// WatchRateLimits keeps the metrics of the rate limits up to date, now and once a
// minute. There are none while GitHub does not answer. It returns when ctx is done.
// c.client remembers the answers too, and refuses other requests while none are left.
func (c *Client) WatchRateLimits(ctx context.Context) {
	ticker := time.NewTicker(limitsInterval)
	defer ticker.Stop()
	failing, none := false, false
	for {
		limits, err := c.rateLimits(ctx)
		if ctx.Err() != nil {
			return
		}
		c.setRateLimits(limits)
		switch {
		case errors.Is(err, errNoLimits):
			if !none {
				c.log.Info().Msg("This GitHub server has no rate limits, so there are no metrics for them")
			}
			none = true
		case err != nil:
			if !failing {
				c.log.Warn().Str("error", shorten(err.Error(), maxLoggedError)).
					Msg("Failed to ask GitHub for its rate limits, so there are no metrics for them until it answers")
			}
		}
		failing = err != nil && !errors.Is(err, errNoLimits)

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// setRateLimits sets the metrics to what GitHub answered. Those that are not in the
// answer are removed, or all without an answer.
func (c *Client) setRateLimits(limits *github.RateLimits) {
	if limits == nil {
		limits = &github.RateLimits{}
	}
	for resource, rate := range map[string]*github.Rate{
		"core": limits.Core, "actions_runner_registration": limits.ActionsRunnerRegistration,
	} {
		if rate == nil {
			c.metrics.RemoveRateLimit(c.cfg.Scope.Name, resource)
		} else {
			c.metrics.RateLimit(c.cfg.Scope.Name, resource, rate.Limit, rate.Remaining)
		}
	}
}

// rateLimits asks GitHub for the limits of the requests to its REST API.
func (c *Client) rateLimits(ctx context.Context) (limits *github.RateLimits, err error) {
	ctx, cancel := context.WithTimeout(ctx, limitsTimeout)
	defer cancel()
	err = c.get("rate_limit", func(api *github.Client) error {
		limits, _, err = api.RateLimit.Get(ctx)
		return err
	})
	var refused *github.ErrorResponse
	switch {
	case errors.As(err, &refused) && refused.Response.StatusCode == http.StatusNotFound:
		return nil, errNoLimits
	case err != nil:
		return nil, err
	case limits == nil:
		return nil, fmt.Errorf("%w: no rate limits", errInvalidAnswer)
	}
	return limits, nil
}
