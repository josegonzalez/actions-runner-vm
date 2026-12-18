// Package client provides an API client for arvmctl.
package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// Client is the arvm API client.
type Client struct {
	baseURL    string
	token      string
	httpClient *http.Client
}

// Runner represents a runner instance. Fields without a value are left out of
// its JSON.
type Runner struct {
	ID             string    `json:"id"`
	Name           string    `json:"name"`
	PoolID         string    `json:"pool_id"`
	BackendType    string    `json:"backend_type"`
	InstanceID     string    `json:"instance_id,omitempty"`
	GitHubRunnerID int64     `json:"github_runner_id,omitempty"`
	State          string    `json:"state"`
	CurrentJobID   int64     `json:"current_job_id,omitempty"`
	ErrorMessage   string    `json:"error_message,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// Pool represents a runner pool.
type Pool struct {
	Name       string   `json:"name"`
	Backend    string   `json:"backend"`
	Labels     []string `json:"labels"`
	MaxRunners int      `json:"max_runners"`
	Enabled    bool     `json:"enabled"`
}

// PoolStatus contains pool status information.
type PoolStatus struct {
	Name           string `json:"name"`
	Enabled        bool   `json:"enabled"`
	TotalRunners   int    `json:"total_runners"`
	IdleRunners    int    `json:"idle_runners"`
	BusyRunners    int    `json:"busy_runners"`
	PendingRunners int    `json:"pending_runners"`
}

// Job represents a job record. Fields without a value are left out of its JSON.
type Job struct {
	ID          int64     `json:"id"`
	GitHubJobID int64     `json:"github_job_id"`
	GitHubRunID int64     `json:"github_run_id,omitempty"`
	RunnerID    string    `json:"runner_id,omitempty"`
	PoolID      string    `json:"pool_id"`
	Repository  string    `json:"repository,omitempty"`
	Workflow    string    `json:"workflow,omitempty"`
	JobName     string    `json:"job_name,omitempty"`
	Labels      []string  `json:"labels,omitempty"`
	Status      string    `json:"status"`
	Result      string    `json:"result,omitempty"`
	QueuedAt    time.Time `json:"queued_at"`
	AssignedAt  time.Time `json:"assigned_at,omitzero"`
	StartedAt   time.Time `json:"started_at,omitzero"`
	CompletedAt time.Time `json:"completed_at,omitzero"`
}

// Token is a new API token. The server does not show Token again.
type Token struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Scopes []string `json:"scopes"`
	Token  string   `json:"token"`
}

// New creates a new API client.
func New(baseURL, token string) *Client {
	return &Client{
		baseURL: baseURL,
		token:   token,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

// doRequest sends a request to path, which is relative to the base URL. Values
// in path must be escaped with url.PathEscape. The query is separate because
// joining paths would escape its question mark.
func (c *Client) doRequest(ctx context.Context, method, path string, query url.Values, body io.Reader) (*http.Response, error) {
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return nil, err
	}
	u = u.JoinPath(path)
	u.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}

	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	req.Header.Set("Content-Type", "application/json")

	return c.httpClient.Do(req)
}

// ListRunners returns a list of runners.
func (c *Client) ListRunners(ctx context.Context, pool, state string) ([]Runner, error) {
	params := url.Values{}
	if pool != "" {
		params.Set("pool", pool)
	}
	if state != "" {
		params.Set("state", state)
	}

	resp, err := c.doRequest(ctx, http.MethodGet, "/api/v1/runners", params, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status: %s", resp.Status)
	}

	var runners []Runner
	if err := json.NewDecoder(resp.Body).Decode(&runners); err != nil {
		return nil, err
	}
	return runners, nil
}

// GetRunner returns a single runner by ID.
func (c *Client) GetRunner(ctx context.Context, id string) (*Runner, error) {
	resp, err := c.doRequest(ctx, http.MethodGet, "/api/v1/runners/"+url.PathEscape(id), nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status: %s", resp.Status)
	}

	var runner Runner
	if err := json.NewDecoder(resp.Body).Decode(&runner); err != nil {
		return nil, err
	}
	return &runner, nil
}

// GetRunnerLogs returns the logs for a runner.
func (c *Client) GetRunnerLogs(ctx context.Context, id string) (string, error) {
	resp, err := c.doRequest(ctx, http.MethodGet, "/api/v1/runners/"+url.PathEscape(id)+"/logs", nil, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unexpected status: %s", resp.Status)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// FollowRunnerLogs follows runner logs in real-time.
func (c *Client) FollowRunnerLogs(ctx context.Context, id string) error {
	resp, err := c.doRequest(ctx, http.MethodGet, "/api/v1/runners/"+url.PathEscape(id)+"/logs", url.Values{"follow": {"true"}}, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status: %s", resp.Status)
	}

	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		fmt.Println(scanner.Text())
	}
	return scanner.Err()
}

// DeleteRunner force terminates a runner.
func (c *Client) DeleteRunner(ctx context.Context, id string) error {
	resp, err := c.doRequest(ctx, http.MethodDelete, "/api/v1/runners/"+url.PathEscape(id), nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("unexpected status: %s", resp.Status)
	}
	return nil
}

// ListPools returns a list of pools.
func (c *Client) ListPools(ctx context.Context) ([]Pool, error) {
	resp, err := c.doRequest(ctx, http.MethodGet, "/api/v1/pools", nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status: %s", resp.Status)
	}

	var pools []Pool
	if err := json.NewDecoder(resp.Body).Decode(&pools); err != nil {
		return nil, err
	}
	return pools, nil
}

// GetPoolStatus returns the status of a pool.
func (c *Client) GetPoolStatus(ctx context.Context, name string) (*PoolStatus, error) {
	resp, err := c.doRequest(ctx, http.MethodGet, "/api/v1/pools/"+url.PathEscape(name)+"/status", nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status: %s", resp.Status)
	}

	var status PoolStatus
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		return nil, err
	}
	return &status, nil
}

// EnablePool enables a pool.
func (c *Client) EnablePool(ctx context.Context, name string) error {
	resp, err := c.doRequest(ctx, http.MethodPost, "/api/v1/pools/"+url.PathEscape(name)+"/enable", nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("unexpected status: %s", resp.Status)
	}
	return nil
}

// DisablePool disables a pool.
func (c *Client) DisablePool(ctx context.Context, name string) error {
	resp, err := c.doRequest(ctx, http.MethodPost, "/api/v1/pools/"+url.PathEscape(name)+"/disable", nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("unexpected status: %s", resp.Status)
	}
	return nil
}

// ListJobs returns job history.
func (c *Client) ListJobs(ctx context.Context, since time.Duration, pool string) ([]Job, error) {
	params := url.Values{}
	params.Set("since", since.String())
	if pool != "" {
		params.Set("pool", pool)
	}

	resp, err := c.doRequest(ctx, http.MethodGet, "/api/v1/jobs", params, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status: %s", resp.Status)
	}

	var jobs []Job
	if err := json.NewDecoder(resp.Body).Decode(&jobs); err != nil {
		return nil, err
	}
	return jobs, nil
}

// CreateToken creates a new API token. It needs a token with the admin scope.
func (c *Client) CreateToken(ctx context.Context, name string, scopes []string) (*Token, error) {
	body, err := json.Marshal(map[string]any{"name": name, "scopes": scopes})
	if err != nil {
		return nil, err
	}

	resp, err := c.doRequest(ctx, http.MethodPost, "/api/v1/tokens", nil, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		return nil, statusError(resp)
	}

	var token Token
	if err := json.NewDecoder(resp.Body).Decode(&token); err != nil {
		return nil, err
	}
	return &token, nil
}

// statusError describes a failed request with the reason that the server gave,
// if there is one.
func statusError(resp *http.Response) error {
	var body struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body.Error == "" {
		return fmt.Errorf("unexpected status: %s", resp.Status)
	}
	return fmt.Errorf("unexpected status: %s: %s", resp.Status, body.Error)
}

// RevokeToken revokes an API token. It needs a token with the admin scope.
func (c *Client) RevokeToken(ctx context.Context, id string) error {
	resp, err := c.doRequest(ctx, http.MethodDelete, "/api/v1/tokens/"+url.PathEscape(id), nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return statusError(resp)
	}
	return nil
}
