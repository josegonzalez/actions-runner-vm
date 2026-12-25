// Package gitea connects arvm to a self-hosted Gitea server.
package gitea

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/pkg/version"
)

// MinimumVersion is the oldest Gitea version that arvm supports.
const MinimumVersion = "28.5.0"

// The statuses of a job. A job that is being canceled is still in progress,
// but ListJobs does not return it.
const (
	JobQueued     = "queued"
	JobInProgress = "in_progress"
	JobCompleted  = "completed"
)

const (
	// requestTimeout limits each request, so that a server that does not answer
	// cannot block its caller.
	requestTimeout = 10 * time.Second
	// pageSize is lowered by the server if its own limit is smaller
	pageSize = 100
	// maxResponseSize is far above what a page of jobs needs
	maxResponseSize = 32 << 20
	// maxMessageLength limits how much of the server's error message is shown
	maxMessageLength = 300
)

// ErrNotFound means that Gitea itself answered that a job or runner does not
// exist. A 404 from anything else, such as a reverse proxy, is another error.
var ErrNotFound = errors.New("not found")

// tokenPattern has the characters that a token in an Authorization header can
// have. None of them change when Go quotes a string, so redact finds them.
var tokenPattern = regexp.MustCompile(`^[A-Za-z0-9._~+/=-]+$`)

// Client sends requests to a Gitea server.
type Client struct {
	http *http.Client
	// baseURL is gitea.url without a slash at the end
	baseURL string
	token   string
	// scopePath is where the API has the jobs and runners of gitea.scope
	scopePath string
	timeout   time.Duration
}

// Job is a workflow job. A re-run creates jobs with new IDs.
type Job struct {
	ID         int64    `json:"id"`
	RunID      int64    `json:"run_id"`
	Name       string   `json:"name"`
	Labels     []string `json:"labels"`
	Status     string   `json:"status"`
	Conclusion string   `json:"conclusion"`
	// RunnerID is 0 until a runner has the job, and stays set when it is done
	RunnerID int64 `json:"runner_id"`
	// RunnerName is empty once an ephemeral runner has finished the job
	RunnerName string `json:"runner_name"`
	// The times are zero until they are known
	CreatedAt   time.Time `json:"created_at"`
	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at"`
	URL         string    `json:"url"`
	// Repository is the owner and name of the job's repository, from URL
	Repository string `json:"-"`
}

// Runner is a runner that is registered with Gitea.
type Runner struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	// Busy can be false while the runner has a job
	Busy bool `json:"busy"`
}

// Online reports whether Gitea heard from the runner in the last minute.
func (r Runner) Online() bool {
	return r.Status == "online"
}

// NewClient creates a client for the server and scope in cfg.
func NewClient(cfg config.GiteaConfig) (*Client, error) {
	// The error does not contain the URL, since it could have credentials
	u, err := url.Parse(cfg.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || strings.ContainsAny(cfg.URL, "?#") {
		return nil, errors.New("gitea.url must look like https://gitea.example.com")
	}

	token := cfg.Token
	if token == "" {
		if cfg.TokenPath == "" {
			return nil, errors.New("gitea.token_path or gitea.token is required")
		}
		content, err := os.ReadFile(cfg.TokenPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read gitea.token_path: %w", err)
		}
		token = string(content)
	}
	token = strings.TrimSpace(token)
	if !tokenPattern.MatchString(token) {
		return nil, errors.New("the Gitea token is empty or has characters that a token cannot have")
	}

	path, err := scopePath(cfg.Scope)
	if err != nil {
		return nil, err
	}
	return &Client{
		http:      &http.Client{CheckRedirect: checkRedirect},
		baseURL:   strings.TrimRight(cfg.URL, "/"),
		token:     token,
		scopePath: path,
		timeout:   requestTimeout,
	}, nil
}

// scopePath returns the API path of the jobs and runners of a scope.
func scopePath(scope config.ScopeConfig) (string, error) {
	switch scope.Type {
	case "instance":
		return "/admin/actions", nil
	case "organization":
		if scope.Name != "" {
			return "/orgs/" + url.PathEscape(scope.Name) + "/actions", nil
		}
		return "", errors.New("gitea.scope.name is required")
	case "repository":
		path, err := repositoryPath(scope.Name)
		if err != nil {
			return "", errors.New("gitea.scope.name must look like owner/repository")
		}
		return path + "/actions", nil
	}
	return "", errors.New("gitea.scope.type must be 'instance', 'organization' or 'repository'")
}

// repositoryPath returns the API path of a repository given as owner/name.
func repositoryPath(repository string) (string, error) {
	owner, name, _ := strings.Cut(repository, "/")
	for _, part := range []string{owner, name} {
		if part == "" || part == "." || part == ".." || strings.Contains(part, "/") {
			return "", fmt.Errorf("invalid repository %q", repository)
		}
	}
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name), nil
}

// checkRedirect only follows redirects that send the same request to the same
// server, for example after a repository was renamed. Any other could give the
// token to another server, or turn a DELETE into a GET that succeeds.
func checkRedirect(req *http.Request, via []*http.Request) error {
	first := via[0]
	if req.URL.Scheme != first.URL.Scheme || req.URL.Host != first.URL.Host || req.Method != first.Method {
		return errors.New("the server redirects to another address, check gitea.url and gitea.scope.name")
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}

// ListJobs returns all jobs of the scope with the given status, sorted by ID.
// A job may be missing if others change their status while pages are read.
func (c *Client) ListJobs(ctx context.Context, status string) ([]Job, error) {
	var jobs []Job
	for page, seen := 1, 0; ; page++ {
		query := url.Values{
			"status": {status},
			"sort":   {"id"},
			"order":  {"asc"},
			"limit":  {strconv.Itoa(pageSize)},
			"page":   {strconv.Itoa(page)},
		}
		var resp struct {
			Jobs       []Job `json:"jobs"`
			TotalCount int   `json:"total_count"`
		}
		err := c.api(ctx, http.MethodGet, c.scopePath+"/jobs?"+query.Encode(), http.StatusOK, &resp)
		if err == nil && resp.Jobs == nil {
			// Gitea always sends the list, even if it is empty
			err = errInvalidResponse
		}
		if err != nil {
			return nil, fmt.Errorf("failed to list %s Gitea jobs: %w", status, err)
		}
		for _, job := range resp.Jobs {
			if err := job.complete(); err != nil {
				return nil, fmt.Errorf("failed to list %s Gitea jobs: %w", status, err)
			}
			jobs = append(jobs, job)
		}
		// The server may use smaller pages than asked for, so a page that is not
		// full is not always the last one
		seen += len(resp.Jobs)
		if len(resp.Jobs) == 0 || seen >= resp.TotalCount {
			break
		}
	}

	// A job is on two pages if another one was added before it
	slices.SortStableFunc(jobs, func(a, b Job) int { return cmp.Compare(a.ID, b.ID) })
	return slices.CompactFunc(jobs, func(a, b Job) bool { return a.ID == b.ID }), nil
}

// GetJob returns a job of a repository, given as owner/name. The error is
// ErrNotFound if the job or its repository does not exist, or if the token may
// not see the repository.
func (c *Client) GetJob(ctx context.Context, repository string, id int64) (*Job, error) {
	path, err := repositoryPath(repository)
	if err != nil {
		return nil, fmt.Errorf("failed to get Gitea job %d: %w", id, err)
	}
	var job Job
	err = c.api(ctx, http.MethodGet, path+"/actions/jobs/"+strconv.FormatInt(id, 10), http.StatusOK, &job)
	if err == nil && job.ID != id {
		err = errInvalidResponse
	}
	if err == nil {
		err = job.complete()
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get Gitea job %d: %w", id, err)
	}
	return &job, nil
}

// complete sets the job's repository and clears the times that Gitea does not
// know yet, which it reports as 1970.
func (j *Job) complete() error {
	for _, t := range []*time.Time{&j.CreatedAt, &j.StartedAt, &j.CompletedAt} {
		if t.Unix() == 0 {
			*t = time.Time{}
		}
	}

	// Only the path counts, since Gitea may know itself by another address. It
	// ends in /repos/{owner}/{name}/actions/jobs/{id}.
	if u, err := url.Parse(j.URL); err == nil {
		parts := strings.Split(u.Path, "/")
		if n := len(parts); n >= 6 && parts[n-6] == "repos" && parts[n-3] == "actions" && parts[n-2] == "jobs" {
			repository := parts[n-5] + "/" + parts[n-4]
			if _, err := repositoryPath(repository); err == nil {
				j.Repository = repository
				return nil
			}
		}
	}
	return fmt.Errorf("job %d has no usable url", j.ID)
}

// GetRunner returns a runner of the scope. The error is ErrNotFound if it does
// not exist, as after an ephemeral runner's job, or is not in the scope.
func (c *Client) GetRunner(ctx context.Context, id int64) (*Runner, error) {
	var runner Runner
	err := c.api(ctx, http.MethodGet, c.runnerPath(id), http.StatusOK, &runner)
	if err == nil && runner.ID != id {
		err = errInvalidResponse
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get Gitea runner %d: %w", id, err)
	}
	return &runner, nil
}

// DeleteRunner deletes a runner of the scope, if it exists.
func (c *Client) DeleteRunner(ctx context.Context, id int64) error {
	err := c.api(ctx, http.MethodDelete, c.runnerPath(id), http.StatusNoContent, nil)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("failed to delete Gitea runner %d: %w", id, err)
	}
	return nil
}

func (c *Client) runnerPath(id int64) string {
	return c.scopePath + "/runners/" + strconv.FormatInt(id, 10)
}

// api sends a request to Gitea's API with the access token.
func (c *Client) api(ctx context.Context, method, path string, want int, out any) error {
	header := http.Header{"Authorization": {"token " + c.token}}
	return c.send(ctx, method, "/api/v1"+path, header, nil, want, out, c.token)
}

// errInvalidResponse has no details, since the response could have a token.
var errInvalidResponse = errors.New("the server sent an invalid response, check that gitea.url is a Gitea server")

// send sends a request and decodes the response into out. Any status other
// than want is an error. Errors never contain the secrets.
func (c *Client) send(ctx context.Context, method, path string, header http.Header, body []byte, want int, out any, secrets ...string) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return redact(err, secrets)
	}
	req.Header = header
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "arvm/"+version.Version)

	resp, err := c.http.Do(req)
	if err != nil {
		return redact(err, secrets)
	}
	defer func() { _ = resp.Body.Close() }()
	content, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if err != nil {
		return redact(err, secrets)
	}

	if resp.StatusCode != want {
		return responseError(resp.StatusCode, content, secrets)
	}
	if out == nil {
		return nil
	}
	if len(content) > maxResponseSize || json.Unmarshal(content, out) != nil {
		return errInvalidResponse
	}
	return nil
}

// responseError describes a response with an unexpected status. It only quotes
// the body if that is an error of Gitea.
func responseError(status int, content []byte, secrets []string) error {
	var body struct {
		Message string `json:"message"`
		URL     string `json:"url"`
	}
	if json.Unmarshal(content, &body) != nil {
		body.Message, body.URL = "", ""
	}
	if status == http.StatusNotFound && body.Message != "" && body.URL != "" {
		return ErrNotFound
	}

	err := fmt.Errorf("the server answered %d", status)
	if text := http.StatusText(status); text != "" {
		err = fmt.Errorf("%w %s", err, text)
	}
	if body.Message != "" {
		// Redact before cutting, which could leave a part of a secret
		message := []rune(redactString(body.Message, secrets))
		if len(message) > maxMessageLength {
			message = append(message[:maxMessageLength], []rune("...")...)
		}
		err = fmt.Errorf("%w: %q", err, string(message))
	}
	return err
}

// redactedError is an error without secrets. It can be compared with errors.Is,
// but does not give access to the original error.
type redactedError struct {
	message string
	err     error
}

func (e *redactedError) Error() string        { return e.message }
func (e *redactedError) Is(target error) bool { return errors.Is(e.err, target) }

// redact removes the URL and the secrets from an error of net/http, which can
// quote what the server sent, for example the address of a redirect.
func redact(err error, secrets []string) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	return &redactedError{message: redactString(err.Error(), secrets), err: err}
}

func redactString(s string, secrets []string) string {
	for _, secret := range secrets {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[redacted]")
		}
	}
	return s
}
