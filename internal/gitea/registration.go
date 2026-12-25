package gitea

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

// registerPath is Gitea's runner service, which accepts plain JSON.
const registerPath = "/api/actions/runner.v1.RunnerService/Register"

// Registration is a new runner with the credentials it needs for its job.
type Registration struct {
	ID   int64
	Name string
	// Token is the runner's own token, which is also in File
	Token string
	// File is the content of gitea-runner's .runner file
	File []byte
}

// runnerFile is the .runner file, as gitea-runner writes it.
type runnerFile struct {
	ID        int64    `json:"id"`
	UUID      string   `json:"uuid"`
	Name      string   `json:"name"`
	Token     string   `json:"token"`
	Address   string   `json:"address"`
	Labels    []string `json:"labels"`
	Ephemeral bool     `json:"ephemeral"`
}

// Register registers a runner that takes one job with one of the labels and
// runs its steps directly on its host.
//
// It is not stopped when ctx is canceled once the runner may exist, since Gitea
// never removes an ephemeral runner that had no job. The caller must then
// delete the returned runner if it has no use for it.
func (c *Client) Register(ctx context.Context, name string, labels []string) (*Registration, error) {
	registration, err := c.register(ctx, name, labels)
	if err != nil {
		return nil, fmt.Errorf("failed to register runner %s with Gitea: %w", name, err)
	}
	return registration, nil
}

func (c *Client) register(ctx context.Context, name string, labels []string) (*Registration, error) {
	registrationToken, err := c.createRegistrationToken(ctx)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	body, err := json.Marshal(struct {
		Name      string   `json:"name"`
		Token     string   `json:"token"`
		Labels    []string `json:"labels"`
		Ephemeral bool     `json:"ephemeral"`
	}{name, registrationToken, labels, true})
	if err != nil {
		return nil, errors.New("failed to encode the request")
	}
	var resp struct {
		Runner struct {
			// Protobuf writes 64-bit numbers as strings in JSON, but json.Number
			// also accepts a plain number
			ID    json.Number `json:"id"`
			UUID  string      `json:"uuid"`
			Name  string      `json:"name"`
			Token string      `json:"token"`
			// Gitea leaves this out if it is false
			Ephemeral bool `json:"ephemeral"`
		} `json:"runner"`
	}
	ctx = context.WithoutCancel(ctx)
	header := http.Header{"Content-Type": {"application/json"}, "Connect-Protocol-Version": {"1"}}
	// The registration token in the body is all that this request needs
	if err := c.send(ctx, http.MethodPost, registerPath, header, body, http.StatusOK, &resp, c.token, registrationToken); err != nil {
		return nil, err
	}

	runner := resp.Runner
	id, err := runner.ID.Int64()
	if err != nil || id <= 0 {
		return nil, errInvalidResponse
	}
	if !runner.Ephemeral {
		// It would take more than one job
		return nil, c.discard(ctx, id, fmt.Errorf("the server did not make the runner ephemeral, arvm needs Gitea %s or later", MinimumVersion))
	}
	if runner.UUID == "" || runner.Token == "" || runner.Name == "" {
		return nil, c.discard(ctx, id, errInvalidResponse)
	}

	hostLabels := make([]string, len(labels))
	for i, label := range labels {
		hostLabels[i] = label + ":host"
	}
	// Indented like the files that gitea-runner writes itself
	file, err := json.MarshalIndent(runnerFile{
		ID:        id,
		UUID:      runner.UUID,
		Name:      runner.Name,
		Token:     runner.Token,
		Address:   c.baseURL,
		Labels:    hostLabels,
		Ephemeral: true,
	}, "", "  ")
	if err != nil {
		return nil, c.discard(ctx, id, errors.New("failed to encode the runner's registration"))
	}
	return &Registration{ID: id, Name: runner.Name, Token: runner.Token, File: append(file, '\n')}, nil
}

// createRegistrationToken returns the token that registers runners of the
// scope. It is shared and can be used again, so it must not leave this package.
func (c *Client) createRegistrationToken(ctx context.Context) (string, error) {
	var resp struct {
		Token string `json:"token"`
	}
	err := c.api(ctx, http.MethodPost, c.scopePath+"/runners/registration-token", http.StatusOK, &resp)
	if err == nil && !tokenPattern.MatchString(resp.Token) {
		err = errInvalidResponse
	}
	if err != nil {
		return "", fmt.Errorf("failed to create a registration token: %w", err)
	}
	return resp.Token, nil
}

// discard deletes a new runner that cannot be used, and returns the reason.
func (c *Client) discard(ctx context.Context, id int64, reason error) error {
	if err := c.DeleteRunner(ctx, id); err != nil {
		return fmt.Errorf("%w; %w", reason, err)
	}
	return reason
}
