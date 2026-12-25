package client

import (
	"context"
	"net/http"
)

// Ready reports whether the server can get jobs. It needs no token. An error
// means that the server did not say so, for example because it does not run.
func (c *Client) Ready(ctx context.Context) (bool, error) {
	resp, err := c.doRequest(ctx, http.MethodGet, "/api/v1/ready", nil, nil)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusServiceUnavailable:
		return false, nil
	}
	return false, statusError(resp)
}
