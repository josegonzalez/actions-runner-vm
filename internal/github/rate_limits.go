package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/google/go-github/v60/github"
)

const (
	// limitsInterval is how often GitHub is asked for the limits of requests.
	limitsInterval = time.Minute
	// maxLimitsInterval is the longest time between two of these requests while they
	// fail, unless GitHub asks for a longer one.
	maxLimitsInterval = time.Hour
	// limitsWarningInterval is the shortest time between two warnings about them.
	limitsWarningInterval = time.Hour
	// limitsTimeout limits each of these requests, including a new token for it.
	limitsTimeout = 10 * time.Second
	// maxAskedWait limits how long GitHub can make arvm wait with these requests.
	maxAskedWait = 24 * time.Hour
)

// askedWait knows how long GitHub asked arvm to wait, in the answer to any request.
type askedWait struct {
	mu    sync.Mutex
	until time.Time
}

// limitRetryAfter changes a number of seconds in an answer that is negative or larger
// than maxAskedWait. The REST client would multiply it without a check, and could then
// send no request for years.
func limitRetryAfter(header http.Header) {
	seconds, err := strconv.Atoi(header.Get("Retry-After"))
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return // No number
	}
	header.Set("Retry-After", strconv.Itoa(min(max(seconds, 0), int(maxAskedWait/time.Second))))
}

// note keeps the time of an answer that refuses a request. limitRetryAfter comes first.
func (w *askedWait) note(resp *http.Response) {
	if w == nil || resp.StatusCode < 400 {
		return
	}
	value, now := resp.Header.Get("Retry-After"), time.Now()
	var wait time.Duration
	if seconds, err := strconv.Atoi(value); err == nil {
		wait = time.Duration(seconds) * time.Second
	} else if date, err := http.ParseTime(value); err == nil {
		wait = min(date.Sub(now), maxAskedWait)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if until := now.Add(wait); wait > 0 && until.After(w.until) {
		w.until = until
	}
}

// left returns how long arvm still has to wait.
func (w *askedWait) left() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return time.Until(w.until)
}

// errNoLimits means that GitHub answered with status 404, as GitHub Enterprise Server
// does without rate limits.
var errNoLimits = errors.New("GitHub has no rate limits")

// WatchRateLimits keeps the metrics of the rate limits up to date, now and once a
// minute. It waits longer after failures, until the limit is reset if this request is
// refused because of it, and while GitHub asked for that in the answer to any request.
// There are no metrics then. It returns when ctx is done.
func (c *Client) WatchRateLimits(ctx context.Context) {
	wait := limitsInterval
	none, warned := false, false
	explained := false // The log says why there are no metrics
	var lastWarning time.Time
	for {
		if left := c.waits.left(); left > 0 {
			c.setRateLimits(nil)
			if !explained && left > limitsInterval {
				c.log.Info().Dur("retry_in", left).
					Msg("GitHub asked arvm to wait, so there are no metrics for its rate limits until then")
				explained = true
			}
			if !sleep(ctx, left) {
				return
			}
			continue // GitHub may have asked for more in the meantime
		}

		limits, err := c.rateLimits(ctx)
		if ctx.Err() != nil {
			return
		}
		c.setRateLimits(limits)
		explained = err != nil // Below, or by an earlier warning
		var used *github.RateLimitError
		switch {
		case err == nil:
			wait, warned = limitsInterval, false
		case errors.As(err, &used):
			// It says that the limit is reached, not that this fails
			wait = min(max(time.Until(used.Rate.Reset.Time), limitsInterval), maxLimitsInterval)
		default:
			wait = min(wait*2, maxLimitsInterval)
		}
		if errors.Is(err, errNoLimits) {
			if !none {
				c.log.Info().Msg("This GitHub server has no rate limits, so there are no metrics for them")
			}
			none = true
		} else if err != nil && !warned && time.Since(lastWarning) >= limitsWarningInterval {
			c.log.Warn().Str("error", shorten(err.Error(), maxLoggedError)).
				Msg("Failed to ask GitHub for its rate limits, so there are no metrics for them until it answers")
			warned, lastWarning = true, time.Now()
		}
		if !sleep(ctx, wait) {
			return
		}
	}
}

// sleep waits, and reports whether ctx is still valid.
func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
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
	err = c.get("rate_limit", func(*github.Client) error {
		limits, _, err = c.limits.RateLimit.Get(ctx)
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
