package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/google/go-github/v60/github"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// RunnerConnection asks the REST API whether a runner is connected, since the scale
// set API does not say that. Anything but a clear answer about the runner with this
// name and ID is types.ConnectionUnknown.
func (c *Client) RunnerConnection(ctx context.Context, name string, id int64) (types.Connection, error) {
	runner, err := c.GetRunner(ctx, id)
	var refused *github.ErrorResponse
	switch {
	case errors.As(err, &refused) && refused.Response.StatusCode == http.StatusNotFound:
		return types.ConnectionUnknown, nil
	case err != nil:
		return "", fmt.Errorf("failed to look up the connection of runner %s: %w", name, markRESTUnavailable(err))
	case runner.GetName() != name, runner.GetID() != id:
		return types.ConnectionUnknown, nil // It is about another runner
	case runner.GetStatus() == "online":
		return types.ConnectionOnline, nil
	case runner.GetStatus() == "offline" && runner.Busy != nil && !*runner.Busy:
		return types.ConnectionOffline, nil
	}
	return types.ConnectionUnknown, nil
}

// markRESTUnavailable is markUnavailable for errors of the REST API. An invalid answer
// counts too, since it is probably not from GitHub, but from a proxy for example.
func markRESTUnavailable(err error) error {
	var connection *url.Error
	var limit *github.RateLimitError
	var secondary *github.AbuseRateLimitError
	var refused *github.ErrorResponse
	unavailable := errors.Is(err, context.DeadlineExceeded) || errors.As(err, &connection) ||
		errors.Is(err, errInvalidAnswer) ||
		errors.As(err, &limit) || errors.As(err, &secondary)
	if errors.As(err, &refused) {
		switch refused.Response.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
			unavailable = true
		}
	}
	if unavailable {
		return fmt.Errorf("%w: %w", types.ErrProviderUnavailable, err)
	}
	return err
}
