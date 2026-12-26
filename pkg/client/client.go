// Package client provides an API client for arvmctl.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
)

// Client is the arvm API client.
type Client struct {
	baseURL    string
	token      string
	httpClient *http.Client
	maxAnswer  int64 // In bytes
}

// Runner represents a runner instance. Provider is github or gitea, or empty if
// the server is too old to send it, and GitHubRunnerID the runner's ID there.
// Fields without a value are left out of its JSON.
type Runner struct {
	ID             string    `json:"id"`
	Name           string    `json:"name"`
	PoolID         string    `json:"pool_id"`
	BackendType    string    `json:"backend_type"`
	Provider       string    `json:"provider"`
	InstanceID     string    `json:"instance_id,omitempty"`
	GitHubRunnerID int64     `json:"github_runner_id,omitempty"`
	State          string    `json:"state"`
	CurrentJobID   int64     `json:"current_job_id,omitempty"`
	ErrorMessage   string    `json:"error_message,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	// KeptUntil is when the machine of a failed job is deleted. It is zero unless the
	// state is kept
	KeptUntil time.Time `json:"kept_until,omitzero"`
}

// Pool represents a runner pool.
type Pool struct {
	Name       string   `json:"name"`
	Backend    string   `json:"backend"`
	Labels     []string `json:"labels"`
	MaxRunners int      `json:"max_runners"`
	Enabled    bool     `json:"enabled"`
	// Available says whether the pool's backend works. It is nil if the server is too old
	// to send it
	Available *bool `json:"available,omitempty"`
}

// PoolStatus contains pool status information.
type PoolStatus struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	// Available says whether the pool's backend works. It is nil if the server is too old
	// to send it
	Available      *bool `json:"available,omitempty"`
	TotalRunners   int   `json:"total_runners"`
	IdleRunners    int   `json:"idle_runners"`
	BusyRunners    int   `json:"busy_runners"`
	PendingRunners int   `json:"pending_runners"`
}

// PauseStatus says whether arvm is paused. Since is zero, and left out of its JSON, if it
// is not. WaitingJobs counts the jobs for arvm that wait for a runner.
type PauseStatus struct {
	Paused      bool      `json:"paused"`
	Since       time.Time `json:"since,omitzero"`
	WaitingJobs int       `json:"waiting_jobs"`
}

// Job represents a job record. Provider is github or gitea, or empty if the
// server is too old to send it, and GitHubJobID and GitHubRunID are the IDs
// there. RunURL is the address of the run at the provider. Fields without a value
// are left out of its JSON.
type Job struct {
	ID          int64     `json:"id"`
	Provider    string    `json:"provider"`
	GitHubJobID int64     `json:"github_job_id"`
	GitHubRunID int64     `json:"github_run_id,omitempty"`
	RunURL      string    `json:"run_url,omitempty"`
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
	Resources   Resources `json:"resources,omitzero"`
}

// Resources is what a job used, apart from what its machine used before. A field is nil,
// and left out of its JSON, if arvm does not know it.
type Resources struct {
	CPUSeconds   *float64 `json:"cpu_seconds,omitempty"`    // CPU time in seconds
	MemoryPeakMB *int64   `json:"memory_peak_mb,omitempty"` // Highest memory of the whole machine
	DiskUsedMB   *int64   `json:"disk_used_mb,omitempty"`   // Highest growth of the disk
	DiskEndMB    *int64   `json:"disk_end_mb,omitempty"`    // Growth of the disk at the end, on Orbstack
}

// UsageReport is how much the jobs that ended since a time used.
type UsageReport struct {
	Since time.Time `json:"since"`
	// CoveredSince is later than Since if the server does not have the jobs before it
	CoveredSince time.Time `json:"covered_since"`
	Usage        []Usage   `json:"usage"`
}

// Usage is what the jobs of a repository used in a pool.
type Usage struct {
	Repository string `json:"repository"` // Empty if it is not known
	Pool       string `json:"pool"`
	Jobs       int    `json:"jobs"`
	// Unknown counts the jobs whose duration is not known. They have no minutes
	Unknown int     `json:"unknown"`
	Minutes float64 `json:"minutes"`
	// BilledMinutes has each job rounded up to a whole minute
	BilledMinutes int64 `json:"billed_minutes"`
	// Cost is nil if the pool has no price
	Cost *float64 `json:"cost,omitempty"`
}

// Token is a new API token. The server does not show Token again. ExpiresAt is
// zero, and left out of its JSON, if the token does not expire.
type Token struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Scopes    []string  `json:"scopes"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

// TokenInfo is a listed API token. It never has the token itself. Fields
// without a value are left out of its JSON.
type TokenInfo struct {
	ID         string    `json:"id"`
	Name       string    `json:"name,omitempty"`
	Scopes     []string  `json:"scopes"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at,omitzero"`
	ExpiresAt  time.Time `json:"expires_at,omitzero"`
	Revoked    bool      `json:"revoked"`
}

// New creates a new API client.
func New(baseURL, token string) *Client {
	return &Client{
		baseURL: baseURL,
		token:   token,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
		maxAnswer: maxAnswerBytes,
	}
}

// doRequest sends a request to path, which is relative to the base URL. Values
// in path must be escaped with url.PathEscape. The query is separate because
// joining paths would escape its question mark.
func (c *Client) doRequest(ctx context.Context, method, path string, query url.Values, body io.Reader) (*http.Response, error) {
	return c.doRequestWith(ctx, c.httpClient, method, path, query, body)
}

// doRequestWith is doRequest with another HTTP client.
func (c *Client) doRequestWith(ctx context.Context, httpClient *http.Client, method, path string, query url.Values, body io.Reader) (*http.Response, error) {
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

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, clean(err)
	}
	resp.Body = cleanBody{resp.Body}
	return resp, nil
}

// cleanError is an error that can have text of the server, or of a proxy. Its
// message is safe to print.
type cleanError struct{ err error }

func (e *cleanError) Error() string { return printable(e.err.Error()) }
func (e *cleanError) Unwrap() error { return e.err }

func clean(err error) error {
	if err == nil {
		return nil
	}
	return &cleanError{err}
}

// maxAnswerBytes limits how much of an answer is read, unless it is a stream. The
// largest answers are lists of jobs, which the server does not cut. A job takes about
// 700 bytes.
const maxAnswerBytes = 256 << 20

// ErrAnswerTooLarge means that an answer of the server was not read to its end.
var ErrAnswerTooLarge = errors.New("the answer of the server is too large")

// limited returns a reader for the body of an answer. It fails if that is larger than
// the limit.
func (c *Client) limited(resp *http.Response) io.Reader {
	return limitedBody{http.MaxBytesReader(nil, resp.Body, c.maxAnswer)}
}

type limitedBody struct{ io.Reader }

func (b limitedBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
		err = fmt.Errorf("%w: more than %d MiB", ErrAnswerTooLarge, tooLarge.Limit>>20)
	}
	return n, err
}

// decode reads the JSON of an answer into v. Its errors can quote the answer.
func (c *Client) decode(resp *http.Response, v any) error {
	return clean(json.NewDecoder(c.limited(resp)).Decode(v))
}

// cleanBody cleans the errors of reading an answer.
type cleanBody struct{ io.ReadCloser }

func (b cleanBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != io.EOF { // Readers compare it without unwrapping
		err = clean(err)
	}
	return n, err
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
		return nil, statusError(resp)
	}

	var runners []Runner
	if err := c.decode(resp, &runners); err != nil {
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
		return nil, statusError(resp)
	}

	var runner Runner
	if err := c.decode(resp, &runner); err != nil {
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
		return "", statusError(resp)
	}

	data, err := io.ReadAll(c.limited(resp))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// FollowRunnerLogs writes the logs of a runner to w, first what exists and then
// what is added. It returns once the runner is gone or the server shuts down,
// or with an error when ctx ends.
func (c *Client) FollowRunnerLogs(ctx context.Context, id string, w io.Writer) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	// The client's timeout includes reading the body, which has no end here.
	// Only apply it until the server answers, and to errors, which do have one.
	httpClient := *c.httpClient
	httpClient.Timeout = 0
	timer := time.AfterFunc(c.httpClient.Timeout, func() { cancel(errors.New("timeout waiting for the server")) })
	resp, err := c.doRequestWith(ctx, &httpClient, http.MethodGet, "/api/v1/runners/"+url.PathEscape(id)+"/logs", url.Values{"follow": {"true"}}, nil)
	defer timer.Stop()
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return statusError(resp)
	}
	timer.Stop()

	_, err = io.Copy(w, resp.Body)
	return err
}

// ErrDeleting means that the server is still deleting a runner. It goes on
// without the client.
var ErrDeleting = errors.New("the runner is still being deleted")

// DeleteRunner deletes a runner and its instance, even if it has a job. It
// returns ErrDeleting if that takes longer than the server waits.
func (c *Client) DeleteRunner(ctx context.Context, id string) error {
	resp, err := c.doRequest(ctx, http.MethodDelete, "/api/v1/runners/"+url.PathEscape(id), nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent:
		return nil
	case http.StatusAccepted:
		return ErrDeleting
	}
	return statusError(resp)
}

// ListPools returns a list of pools.
func (c *Client) ListPools(ctx context.Context) ([]Pool, error) {
	resp, err := c.doRequest(ctx, http.MethodGet, "/api/v1/pools", nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, statusError(resp)
	}

	var pools []Pool
	if err := c.decode(resp, &pools); err != nil {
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
		return nil, statusError(resp)
	}

	var status PoolStatus
	if err := c.decode(resp, &status); err != nil {
		return nil, err
	}
	return &status, nil
}

// EnablePool enables a pool.
func (c *Client) EnablePool(ctx context.Context, name string) error {
	return c.post(ctx, "/api/v1/pools/"+url.PathEscape(name)+"/enable")
}

// DisablePool disables a pool, which also removes its runners that have no job.
func (c *Client) DisablePool(ctx context.Context, name string) error {
	return c.post(ctx, "/api/v1/pools/"+url.PathEscape(name)+"/disable")
}

// GetPause returns whether arvm is paused.
func (c *Client) GetPause(ctx context.Context) (*PauseStatus, error) {
	resp, err := c.doRequest(ctx, http.MethodGet, "/api/v1/pause", nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, statusError(resp)
	}

	var status PauseStatus
	if err := c.decode(resp, &status); err != nil {
		return nil, err
	}
	return &status, nil
}

// Pause makes arvm create no runners and remove those that have no job, until Resume.
func (c *Client) Pause(ctx context.Context) error { return c.post(ctx, "/api/v1/pause") }

// Resume ends a pause.
func (c *Client) Resume(ctx context.Context) error { return c.post(ctx, "/api/v1/resume") }

// post sends a request that has neither a body nor an answer.
func (c *Client) post(ctx context.Context, path string) error {
	resp, err := c.doRequest(ctx, http.MethodPost, path, nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return statusError(resp)
	}
	return nil
}

// ListJobs returns job history.
func (c *Client) ListJobs(ctx context.Context, since time.Duration, pool string) ([]Job, error) {
	params := url.Values{}
	// Sent in hours, which servers without days in since also accept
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
		return nil, statusError(resp)
	}

	var jobs []Job
	if err := c.decode(resp, &jobs); err != nil {
		return nil, err
	}
	return jobs, nil
}

// GetUsage returns how much the jobs of each repository and pool used, with the most
// minutes first. An empty pool stands for all pools.
func (c *Client) GetUsage(ctx context.Context, since time.Duration, pool string) (*UsageReport, error) {
	params := url.Values{}
	params.Set("since", since.String())
	if pool != "" {
		params.Set("pool", pool)
	}

	resp, err := c.doRequest(ctx, http.MethodGet, "/api/v1/usage", params, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, statusError(resp)
	}

	var report UsageReport
	if err := c.decode(resp, &report); err != nil {
		return nil, err
	}
	return &report, nil
}

// ErrTokenMayExist means that the server may have created a token, although
// CreateToken did not get it. ListTokens shows whether it did.
var ErrTokenMayExist = errors.New("a token may have been created")

// CreateToken creates a new API token, which expires after expiresIn, or never
// if that is 0. It needs a token with the admin scope. Its error matches
// ErrTokenMayExist, besides its cause, unless the server refused the request or
// was never reached.
func (c *Client) CreateToken(ctx context.Context, name string, scopes []string, expiresIn time.Duration) (*Token, error) {
	request := map[string]any{"name": name, "scopes": scopes}
	// Servers that do not know the field refuse it.
	if expiresIn != 0 {
		request["expires_in"] = expiresIn.String()
	}
	body, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}

	transport := &tokenTransport{next: c.httpClient.Transport}
	httpClient := *c.httpClient
	httpClient.Transport = transport
	token, refused, err := c.createToken(ctx, &httpClient, body)
	if err != nil && !refused && transport.reached.Load() {
		err = fmt.Errorf("%w: %w", err, ErrTokenMayExist)
	}
	return token, err
}

// createToken also reports whether an error means that the server refused.
func (c *Client) createToken(ctx context.Context, httpClient *http.Client, body []byte) (token *Token, refused bool, err error) {
	resp, err := c.doRequestWith(ctx, httpClient, http.MethodPost, "/api/v1/tokens", nil, bytes.NewReader(body))
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		reason := errorReason(resp)
		return nil, refusedToken(resp.StatusCode, reason), newStatusError(resp, reason)
	}

	token = &Token{}
	if err := c.decode(resp, token); err != nil {
		return nil, false, err
	}
	if token.ID == "" || token.Token == "" {
		return nil, false, errors.New("the server sent no ID or no token")
	}
	return token, false, nil
}

// refusedToken reports whether a status means that there is no new token. A proxy
// can also answer after the server created one, but usually not with a reason
// like the server gives for its own errors.
func refusedToken(status int, reason string) bool {
	switch status {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return false // The server never sends these
	}
	return status >= 400 && status < 500 || status >= 500 && reason != ""
}

// tokenTransport notes whether the last request can have reached a server that
// created a token.
type tokenTransport struct {
	next    http.RoundTripper
	reached atomic.Bool
}

func (t *tokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	next := t.next
	if next == nil {
		next = http.DefaultTransport
	}
	// Some redirects turn the request into one that creates nothing
	if r.Method != http.MethodPost {
		return next.RoundTrip(r)
	}
	ctx := httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { t.reached.Store(true) },
	})
	resp, err := next.RoundTrip(r.WithContext(ctx))
	if err == nil && resp.StatusCode >= 300 && resp.StatusCode < 400 {
		t.reached.Store(false) // The server sent the request elsewhere instead
	}
	return resp, err
}

// ListTokens returns every API token, oldest first, including revoked ones. It
// needs a token with the admin scope.
func (c *Client) ListTokens(ctx context.Context) ([]TokenInfo, error) {
	resp, err := c.doRequest(ctx, http.MethodGet, "/api/v1/tokens", nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, statusError(resp)
	}

	var tokens []TokenInfo
	if err := c.decode(resp, &tokens); err != nil {
		return nil, err
	}
	return tokens, nil
}

// maxErrorBytes limits how much of the answer to a failed request is read.
const maxErrorBytes = 16 << 10

// statusError describes a failed request with the reason that the server gave,
// if there is one.
func statusError(resp *http.Response) error {
	return newStatusError(resp, errorReason(resp))
}

func newStatusError(resp *http.Response, reason string) error {
	text := "unexpected status: " + printable(resp.Status)
	if reason != "" {
		text += ": " + reason
	}
	return &StatusError{StatusCode: resp.StatusCode, text: text}
}

// StatusError means that the server answered a request with an unexpected status.
type StatusError struct {
	StatusCode int
	text       string
}

func (e *StatusError) Error() string { return e.text }

// errorReason returns the reason that the server gave for an error, or nothing
// if it cannot be read.
func errorReason(resp *http.Response) string {
	var body struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxErrorBytes)).Decode(&body); err != nil {
		return ""
	}
	return printable(body.Error)
}

// printable returns text of the server on one line, without the characters that
// control a terminal or change how other text is shown.
func printable(text string) string {
	text = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsPrint(r):
			return r
		default:
			return unicode.ReplacementChar
		}
	}, text)
	return strings.Join(strings.Fields(text), " ")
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
