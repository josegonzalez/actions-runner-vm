package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
)

const (
	// maxRateLimitWait limits how long GitHub can make arvm wait before it
	// connects or creates a runner again.
	maxRateLimitWait = time.Hour
	// secondaryRateLimitWait is the shortest wait after a secondary rate limit
	// for which GitHub gave no time.
	secondaryRateLimitWait = time.Minute
	// maxClientWait limits each wait of the scale set client between two attempts
	// of a request. arvm knows nothing of these waits.
	maxClientWait = time.Minute
)

// retryConfig returns how the scale set client repeats requests: as usual, but
// without long waits, and not after a refused redirect. Message sessions use the
// same configuration.
func retryConfig() scaleset.RetryConfig {
	retry := scaleset.DefaultRetryConfig()
	retry.OnRateLimit = onRateLimit
	// Another attempt would get the same redirect
	retry.ShouldRetry = func(ctx context.Context, resp *http.Response, err error) (bool, error) {
		if errors.Is(err, errRefusedRedirect) {
			return false, ctx.Err()
		}
		return scaleset.DefaultShouldRetry(ctx, resp, err)
	}
	// Status 503 can come with a time as well, but is not a rate limit
	retry.Backoff = func(waitMin, waitMax time.Duration, attempt int, resp *http.Response) time.Duration {
		return min(scaleset.DefaultBackoff(waitMin, waitMax, attempt, resp), maxClientWait)
	}
	return retry
}

// onRateLimit decides whether the scale set client repeats a request after a rate
// limit. A wait of 0 leaves the time to Backoff.
func onRateLimit(ctx context.Context, limit *scaleset.RateLimitError) (time.Duration, bool) {
	if limit.RetryAfter > maxClientWait {
		return 0, false
	}
	// GitHub may refuse a new registration token at first. The client repeats this
	// request by itself, but not if it has a function like this one.
	if limit.StatusCode == http.StatusForbidden && strings.Contains(limit.Error(), "/actions/runner-registration ") {
		return 0, true
	}
	return scaleset.DefaultOnRateLimit(ctx, limit)
}

// rateLimit keeps requests of one kind from being sent while GitHub asks for a
// longer wait than the scale set client does by itself. The listener does not need
// it, since it waits before it connects again.
type rateLimit struct {
	requests string // Name for the log
	log      *logging.Logger
	now      func() time.Time

	mu    sync.Mutex
	until time.Time
	limit scaleset.RateLimitError // The last one
}

func newRateLimit(requests string, log *logging.Logger) *rateLimit {
	return &rateLimit{requests: requests, log: log, now: time.Now}
}

// active returns an error with the time that is left of a wait, or nil if there
// is none.
func (l *rateLimit) active() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	left := l.until.Sub(l.now())
	if left <= 0 {
		return nil
	}
	return fmt.Errorf("no request was sent to GitHub: %w", &scaleset.RateLimitError{
		Kind: l.limit.Kind, StatusCode: l.limit.StatusCode, RetryAfter: left,
	})
}

// do sends a request, unless there is a wait. The error of the request can start
// one.
func (l *rateLimit) do(send func() error) error {
	if err := l.active(); err != nil {
		return err
	}
	err := send()
	var limit *scaleset.RateLimitError
	if !errors.As(err, &limit) || limit.RetryAfter <= maxClientWait {
		return err
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	now, wait := l.now(), min(limit.RetryAfter, maxRateLimitWait)
	if !now.Before(l.until) {
		l.log.Warn().Str("requests", l.requests).Dur("retry_in", wait).Msg("GitHub limits the rate of requests")
	}
	if until := now.Add(wait); until.After(l.until) {
		l.until, l.limit = until, *limit
	}
	return err
}
