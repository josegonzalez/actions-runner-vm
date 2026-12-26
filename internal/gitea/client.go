// Package gitea connects arvm to a self-hosted Gitea server.
package gitea

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/hide"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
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
	// maxJobsSize limits an answer with jobs. The users of a repository choose
	// its steps and labels, which can take many megabytes, but are not kept.
	// A page of 100 usual jobs takes less than one.
	maxJobsSize = 8 << 20
	// maxAnswerSize limits all other answers
	maxAnswerSize = 4 << 20
	// maxMessageLength limits how much of the server's error message is shown
	maxMessageLength = 300
)

var (
	// ErrNotFound means that a job or runner does not exist, although the token
	// may see the place where it would be. Only GetJob and GetRunner return it.
	ErrNotFound = errors.New("not found")
	// ErrRepositoryNotFound means that a job's repository does not exist or that
	// the token cannot see it, which Gitea does not tell apart.
	ErrRepositoryNotFound = errors.New("the repository does not exist or the token cannot see it")

	// These have no details, since the response could have a token
	errInvalidResponse = errors.New("the server sent an invalid response, check that gitea.url is a Gitea server")
	errTooLarge        = errors.New("the server's answer is too large")
)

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
	// timeout limits each request, and listTimeout all requests for a list
	timeout     time.Duration
	listTimeout time.Duration
	maxJobsSize int
}

// Format prints the client without its token.
func (c *Client) Format(f fmt.State, _ rune) {
	_, _ = fmt.Fprintf(f, "{%s %s}", c.baseURL, c.scopePath)
}

// Runner is a runner that is registered with Gitea.
type Runner struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	// Busy can be false while the runner has a job
	Busy      bool `json:"busy"`
	Ephemeral bool `json:"ephemeral"`
}

// Online reports whether Gitea heard from the runner in the last minute.
func (r Runner) Online() bool {
	return r.Status == "online"
}

// NewClient creates a client for the server and scope in cfg. m counts its requests.
func NewClient(cfg config.GiteaConfig, m *metrics.Metrics) (*Client, error) {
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
		if err != nil && hide.IsGiteaToken(cfg.TokenPath) {
			return nil, errors.New("gitea.token_path is a token, but it must be the path of a file that has the token")
		}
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
	// net/http logs what a server sends on an idle connection, which could be a
	// token that the server got before
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableKeepAlives = true
	return &Client{
		http:        &http.Client{Transport: &instrumentedTransport{next: transport, metrics: m}, CheckRedirect: checkRedirect},
		baseURL:     strings.TrimRight(cfg.URL, "/"),
		token:       token,
		scopePath:   path,
		timeout:     requestTimeout,
		listTimeout: listTimeout,
		maxJobsSize: maxJobsSize,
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

// GetRunner returns a runner of the scope. The error is ErrNotFound if it does
// not exist, as after an ephemeral runner's job, or is not in the scope.
func (c *Client) GetRunner(ctx context.Context, id int64) (*Runner, error) {
	var runner Runner
	err := c.api(ctx, http.MethodGet, c.runnerPath(id), http.StatusOK, decodeInto(&runner, maxAnswerSize))
	if isMissing(err) {
		err = c.confirmGone(ctx, c.scopePath+"/runners", "runners")
	}
	if err == nil && runner.ID != id {
		err = errInvalidResponse
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get Gitea runner %d: %w", id, err)
	}
	return &runner, nil
}

// DisableRunner makes Gitea give a runner no more jobs. One that it has goes on,
// and Gitea may still be choosing one for a moment. The error is ErrNotFound as for
// GetRunner.
func (c *Client) DisableRunner(ctx context.Context, id int64) error {
	var runner struct {
		ID       int64 `json:"id"`
		Disabled bool  `json:"disabled"`
	}
	header := http.Header{"Authorization": {"token " + c.token}, "Content-Type": {"application/json"}}
	err := c.send(ctx, http.MethodPatch, "/api/v1"+c.runnerPath(id), header, []byte(`{"disabled":true}`), http.StatusOK,
		decodeInto(&runner, maxAnswerSize), c.token)
	if isMissing(err) {
		err = c.confirmGone(ctx, c.scopePath+"/runners", "runners")
	}
	if err == nil && (runner.ID != id || !runner.Disabled) {
		err = errInvalidResponse
	}
	if err != nil {
		return fmt.Errorf("failed to disable Gitea runner %d: %w", id, err)
	}
	return nil
}

// DeleteRunner deletes a runner of the scope, if it exists.
func (c *Client) DeleteRunner(ctx context.Context, id int64) error {
	return c.deleteRunner(ctx, id)
}

func (c *Client) deleteRunner(ctx context.Context, id int64, secrets ...string) error {
	err := c.api(ctx, http.MethodDelete, c.runnerPath(id), http.StatusNoContent, nil, secrets...)
	if isMissing(err) {
		err = c.confirmGone(ctx, c.scopePath+"/runners", "runners", secrets...)
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("failed to delete Gitea runner %d: %w", id, err)
	}
	return nil
}

func (c *Client) runnerPath(id int64) string {
	return c.scopePath + "/runners/" + strconv.FormatInt(id, 10)
}

// confirmGone finds out what a 404 for a runner or job means. Gitea also sends
// one if the token may not see the scope or repository, for example because its
// user was removed from it. The list that the runner or job would be in needs
// the same access, so only if that works the error is ErrNotFound.
func (c *Client) confirmGone(ctx context.Context, listPath, field string, secrets ...string) error {
	if err := c.canList(ctx, listPath, field, secrets...); err != nil {
		return fmt.Errorf("cannot tell whether it exists: %w", err)
	}
	return ErrNotFound
}

// CheckAccess returns an error if the token cannot list the runners of the scope.
// It changes nothing, so it cannot tell whether the token may create runners.
func (c *Client) CheckAccess(ctx context.Context) error {
	if err := c.canList(ctx, c.scopePath+"/runners", "runners"); err != nil {
		return fmt.Errorf("failed to list the runners of gitea.scope: %w", err)
	}
	return nil
}

// canList returns an error if a list of the API cannot be read. field is its name
// in the answer, of which only the start is read, since the entries can be of any
// size.
func (c *Client) canList(ctx context.Context, path, field string, secrets ...string) error {
	return c.api(ctx, http.MethodGet, path+"?limit=1", http.StatusOK, func(r *answerReader) error {
		r.left = maxAnswerSize
		dec := json.NewDecoder(r)
		for _, want := range []json.Token{json.Delim('{'), field, json.Delim('[')} {
			if token, err := dec.Token(); err != nil || token != want {
				return errInvalidResponse
			}
		}
		return nil
	}, secrets...)
}

// api sends a request to Gitea's API with the access token.
func (c *Client) api(ctx context.Context, method, path string, want int, decode func(*answerReader) error, secrets ...string) error {
	header := http.Header{"Authorization": {"token " + c.token}}
	return c.send(ctx, method, "/api/v1"+path, header, nil, want, decode, append(secrets, c.token)...)
}

// send sends a request and passes the body of the response to decode. Any
// status other than want is an error. Errors never contain the secrets, but
// decode must not return any that quote the response. They match
// types.ErrProviderUnavailable if other requests would fail too.
func (c *Client) send(ctx context.Context, method, path string, header http.Header, body []byte, want int, decode func(*answerReader) error, secrets ...string) error {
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
		return fmt.Errorf("%w: %w", types.ErrProviderUnavailable, redact(err, secrets))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != want {
		// Part of an error is as good as none
		content, _ := io.ReadAll(io.LimitReader(resp.Body, maxAnswerSize))
		return newStatusError(resp.StatusCode, content, secrets)
	}
	if decode == nil {
		return nil
	}
	answer := &answerReader{reader: resp.Body}
	if err := decode(answer); err != nil {
		// Reading can also fail with another error if the time is up
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if answer.err != nil && !errors.Is(answer.err, errTooLarge) {
			return fmt.Errorf("%w: %w", types.ErrProviderUnavailable, redact(answer.err, secrets))
		}
		return err
	}
	return nil
}

// decodeInto decodes an answer of up to maxSize bytes into out.
func decodeInto(out any, maxSize int) func(*answerReader) error {
	return func(r *answerReader) error {
		r.left = maxSize
		if json.NewDecoder(r).Decode(out) != nil {
			return r.invalid()
		}
		return nil
	}
}

// answerReader reads the body of an answer up to a limit that its user sets. It
// keeps its error, since a decoder may only report that the JSON is incomplete.
type answerReader struct {
	reader io.Reader
	left   int
	err    error
}

// invalid returns the error for an answer that could not be decoded.
func (r *answerReader) invalid() error {
	if errors.Is(r.err, errTooLarge) {
		return errTooLarge
	}
	return errInvalidResponse
}

func (r *answerReader) Read(p []byte) (int, error) {
	if r.left == 0 {
		r.err = errTooLarge
		return 0, r.err
	}
	n, err := r.reader.Read(p[:min(len(p), r.left)])
	r.left -= n
	if err != nil && !errors.Is(err, io.EOF) {
		r.err = err
	}
	return n, err
}

// statusError is a response with an unexpected status.
type statusError struct {
	// missing is set if Gitea itself answered 404. A reverse proxy can do so
	// too, for example while Gitea restarts.
	missing bool
	// refused is set if the runner service itself answered, which means that it
	// is done with the request
	refused bool
	// unavailable is set if other requests would get the same answer
	unavailable bool
	text        string
}

func (e *statusError) Error() string { return e.text }

func (e *statusError) Is(target error) bool {
	return e.unavailable && target == types.ErrProviderUnavailable
}

// isMissing reports whether err is a 404 from Gitea itself.
func isMissing(err error) bool {
	var status *statusError
	return errors.As(err, &status) && status.missing
}

// newStatusError describes a response with an unexpected status. It only quotes
// the body if that is an error of Gitea.
func newStatusError(status int, content []byte, secrets []string) error {
	type errorBody struct {
		Message string `json:"message"`
		URL     string `json:"url"`
		Code    string `json:"code"`
	}
	var body errorBody
	if json.Unmarshal(content, &body) != nil {
		body = errorBody{}
	}

	text := strings.TrimSpace(fmt.Sprintf("the server answered %d %s", status, http.StatusText(status)))
	if body.Message != "" {
		// Redact before cutting, which could leave a part of a secret
		message := []rune(redactString(body.Message, secrets))
		if len(message) > maxMessageLength {
			message = append(message[:maxMessageLength], []rune("...")...)
		}
		text += fmt.Sprintf(": %q", string(message))
	}
	missing := status == http.StatusNotFound && body.Message != "" && body.URL != ""
	if missing {
		text += ", check gitea.scope and what the token has access to"
	}
	unavailable := false
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		unavailable = true
	case http.StatusNotFound:
		// Not from Gitea itself, so a proxy cannot reach it
		unavailable = !missing
	}
	return &statusError{missing: missing, refused: body.Message != "" && body.Code != "", unavailable: unavailable, text: text}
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
