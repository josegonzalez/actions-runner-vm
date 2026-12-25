package gitea

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"

	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// registerPath is Gitea's runner service, which accepts plain JSON.
const registerPath = "/api/actions/runner.v1.RunnerService/Register"

// Registration is a new runner with the credentials it needs for its job. Other
// types should store the pointer: fmt does not use Format for unexported fields,
// so %v would print the credentials of a stored value, but only the address of a
// pointer. %s and %q follow pointers too, so never use them for such a type.
type Registration struct {
	ID   int64
	Name string
	// Token is the runner's own token, which is also in File
	Token string `json:"-"`
	// File is the content of gitea-runner's .runner file
	File []byte `json:"-"`
}

// Format prints the registration without its credentials.
func (r Registration) Format(f fmt.State, _ rune) {
	_, _ = fmt.Fprintf(f, "{%d %s}", r.ID, r.Name)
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

// JITConfigurer returns what registers the runners of pools with these labels. Only
// the credentials of the new runner are passed on.
func (c *Client) JITConfigurer(labels []string) types.JITConfigurer {
	return func(ctx context.Context, name string) (*types.JITConfig, error) {
		runner, err := c.Register(ctx, name, labels)
		if err != nil {
			return nil, err
		}
		return &types.JITConfig{RunnerID: runner.ID, Encoded: string(runner.File), Secrets: []string{runner.Token}}, nil
	}
}

// Register registers a runner that takes one job with one of the labels and
// runs its steps directly on its host.
//
// It is not stopped when ctx is canceled once the runner may exist, since Gitea
// never removes an ephemeral runner that had no job. The caller must then
// delete the returned runner if it has no use for it.
//
// The name must be new for each call, since a runner whose registration gets no
// usable answer is looked up by its name and deleted.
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
	if err := c.send(ctx, http.MethodPost, registerPath, header, body, http.StatusOK, decodeInto(&resp, maxAnswerSize), c.token, registrationToken); err != nil {
		return nil, c.discardLost(ctx, name, err, registrationToken)
	}

	runner := resp.Runner
	id, err := runner.ID.Int64()
	if err != nil || id <= 0 {
		return nil, c.discardLost(ctx, name, errInvalidResponse, registrationToken)
	}
	secrets := []string{registrationToken, runner.Token}
	if !runner.Ephemeral {
		// It would take more than one job
		return nil, c.discard(ctx, id, fmt.Errorf("the server did not make the runner ephemeral, arvm needs Gitea %s or later", MinimumVersion), secrets...)
	}
	if runner.UUID == "" || runner.Name == "" || !tokenPattern.MatchString(runner.Token) ||
		runner.Token == registrationToken || runner.Token == c.token {
		// A job can read the runner's token, so it must not be another one
		return nil, c.discard(ctx, id, errInvalidResponse, secrets...)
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
		return nil, c.discard(ctx, id, errors.New("failed to encode the runner's registration"), secrets...)
	}
	return &Registration{ID: id, Name: runner.Name, Token: runner.Token, File: append(file, '\n')}, nil
}

// createRegistrationToken returns the token that registers runners of the
// scope. It is shared and can be used again, so it must not leave this package.
func (c *Client) createRegistrationToken(ctx context.Context) (string, error) {
	var resp struct {
		Token string `json:"token"`
	}
	err := c.api(ctx, http.MethodPost, c.scopePath+"/runners/registration-token", http.StatusOK, decodeInto(&resp, maxAnswerSize))
	if err == nil && !tokenPattern.MatchString(resp.Token) {
		err = errInvalidResponse
	}
	if err != nil {
		return "", fmt.Errorf("failed to create a registration token: %w", err)
	}
	return resp.Token, nil
}

// discard deletes a new runner that cannot be used, and returns the reason.
func (c *Client) discard(ctx context.Context, id int64, reason error, secrets ...string) error {
	if err := c.deleteRunner(ctx, id, secrets...); err != nil {
		return fmt.Errorf("%w; %w", reason, err)
	}
	return reason
}

// discardLost deletes the runner of a registration that got no usable answer,
// and returns the reason. The error says if the runner may still exist.
func (c *Client) discardLost(ctx context.Context, name string, reason error, secrets ...string) error {
	var redacted *redactedError
	var netErr *net.OpError
	if errors.As(reason, &redacted) && errors.As(redacted.err, &netErr) && netErr.Op == "dial" {
		// The request was never sent
		return reason
	}

	id, err := c.findUnused(ctx, name, secrets)
	if err == nil && id != 0 {
		return c.discard(ctx, id, reason, secrets...)
	}
	var status *statusError
	if err == nil && errors.As(reason, &status) && status.refused {
		// The runner cannot appear later, as it could after a proxy's error
		return reason
	}
	return fmt.Errorf("%w; a runner with this name may be left in Gitea", reason)
}

// findUnused returns the ID of the ephemeral runner with a name if it never
// connected to Gitea, or 0 if there is none. More than one is an error.
func (c *Client) findUnused(ctx context.Context, name string, secrets []string) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var found int64
	// Gitea lists these runners last and cannot filter by name
	for page := 1; ; page++ {
		var list struct {
			Runners []Runner `json:"runners"`
		}
		path := c.scopePath + "/runners?limit=" + strconv.Itoa(pageSize) + "&page=" + strconv.Itoa(page)
		if err := c.api(ctx, http.MethodGet, path, http.StatusOK, decodeInto(&list, maxAnswerSize), secrets...); err != nil {
			return 0, err
		}
		for _, runner := range list.Runners {
			if runner.Name != name || !runner.Ephemeral || runner.Online() || runner.ID == found {
				continue
			}
			if found != 0 {
				return 0, errors.New("more than one runner has this name")
			}
			found = runner.ID
		}
		if len(list.Runners) == 0 {
			return found, nil
		}
	}
}
