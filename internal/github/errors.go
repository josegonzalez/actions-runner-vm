package github

import (
	"context"
	"regexp"
	"strings"

	"github.com/actions/scaleset"
	"github.com/google/go-github/v60/github"
)

const quoted = `"(?:[^"\\]|\\.)*"`

var (
	// answerRe matches the scale set client's description of a request that GitHub
	// answered with success, and the reason why it still failed.
	answerRe = regexp.MustCompile(`(?s)( failed\(status="2[0-9]{2}(?:[^"\\]|\\.)*"(?:, [a-z_]+=` + quoted + `)*\)): (.*)`)
	// safeReasonRe matches the reasons that come without the answer.
	safeReasonRe = regexp.MustCompile(`^(failed to (send request|(read|close) the response body): |failed to parse message response: unsupported |multiple runner )`)
	// headerRe matches the errors of net/http that quote a line of an answer.
	headerRe = regexp.MustCompile(`(malformed (?:MIME|HTTP) [A-Za-z :]*[A-Za-z]):? ` + quoted)
	// parseRe matches the error about an invalid address, whose reason can quote a
	// part of it too.
	parseRe = regexp.MustCompile(`(?s)parse ` + quoted + `: .*`)
	// addressRe matches addresses: in quotes, as both clients describe requests,
	// where the query can have spaces, and up to a space.
	addressRe = regexp.MustCompile(`"https?://(?:[^"\\]|\\.)*"` +
		`|(?:GET|POST|PUT|PATCH|DELETE) https?://.*?(?: failed[(:]|: [0-9]{3} )` +
		`|https?://\S*`)
	// addressEndRe matches what is not part of an address in a match of addressRe.
	addressEndRe = regexp.MustCompile(`(?:"| failed[(:]|: [0-9]{3} |:)$`)
)

// detailError is an error whose text leaves out details that can be secret. It can
// be compared with errors.Is and errors.As like the original one.
type detailError struct {
	text string
	err  error
}

func (e *detailError) Error() string { return e.text }
func (e *detailError) Unwrap() error { return e.err }

// hideDetails removes everything from the text of an error that can have a token,
// a signature or a runner's configuration: all of an address but its scheme, host
// and path, and the content of answers that cannot be read.
func hideDetails(err error) error {
	if err == nil {
		return nil
	}
	if text := withoutDetails(err.Error()); text != err.Error() {
		return &detailError{text, err}
	}
	return err
}

func withoutDetails(text string) string {
	if m := answerRe.FindStringSubmatchIndex(text); m != nil && !safeReasonRe.MatchString(text[m[4]:]) {
		text = text[:m[3]] + ": GitHub sent an invalid answer"
	}
	text = headerRe.ReplaceAllString(text, "$1")
	text = parseRe.ReplaceAllString(text, "invalid address")
	return addressRe.ReplaceAllStringFunc(text, func(match string) string {
		end := addressEndRe.FindString(match)
		before, address, _ := strings.Cut(strings.TrimSuffix(match, end), "://")
		if i := strings.IndexAny(address, "?#"); i >= 0 {
			address = address[:i]
		}
		host, path, hasPath := strings.Cut(address, "/")
		host = host[strings.LastIndex(host, "@")+1:]
		if hasPath {
			host += "/"
		}
		return before + "://" + host + path + end
	})
}

// withoutDetailsIn is hideDetails for the results of a call.
func withoutDetailsIn[T any](result T, err error) (T, error) {
	return result, hideDetails(err)
}

// rest calls the REST API. All its requests are sent with this method, so that
// their errors have no secrets.
func (c *Client) rest(call func(api *github.Client) error) error {
	return hideDetails(call(c.client))
}

// scaleSetCalls has the calls of the scale set client that arvm uses. It does not
// embed the client, so that no error can bypass hideDetails.
type scaleSetCalls struct {
	client *scaleset.Client
}

func (c scaleSetCalls) GetRunnerScaleSet(ctx context.Context, runnerGroupID int, name string) (*scaleset.RunnerScaleSet, error) {
	return withoutDetailsIn(c.client.GetRunnerScaleSet(ctx, runnerGroupID, name))
}

func (c scaleSetCalls) GetRunnerScaleSetByID(ctx context.Context, id int) (*scaleset.RunnerScaleSet, error) {
	return withoutDetailsIn(c.client.GetRunnerScaleSetByID(ctx, id))
}

func (c scaleSetCalls) ListRunnerScaleSets(ctx context.Context, runnerGroupID int) ([]scaleset.RunnerScaleSet, error) {
	return withoutDetailsIn(c.client.ListRunnerScaleSets(ctx, runnerGroupID))
}

func (c scaleSetCalls) CreateRunnerScaleSet(ctx context.Context, set *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	return withoutDetailsIn(c.client.CreateRunnerScaleSet(ctx, set))
}

func (c scaleSetCalls) UpdateRunnerScaleSet(ctx context.Context, id int, set *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	return withoutDetailsIn(c.client.UpdateRunnerScaleSet(ctx, id, set))
}

func (c scaleSetCalls) DeleteRunnerScaleSet(ctx context.Context, id int) error {
	return hideDetails(c.client.DeleteRunnerScaleSet(ctx, id))
}

func (c scaleSetCalls) GenerateJitRunnerConfig(ctx context.Context, setting *scaleset.RunnerScaleSetJitRunnerSetting, scaleSetID int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	return withoutDetailsIn(c.client.GenerateJitRunnerConfig(ctx, setting, scaleSetID))
}

func (c scaleSetCalls) GetRunnerByName(ctx context.Context, name string) (*scaleset.RunnerReference, error) {
	return withoutDetailsIn(c.client.GetRunnerByName(ctx, name))
}

func (c scaleSetCalls) RemoveRunner(ctx context.Context, id int64) error {
	return hideDetails(c.client.RemoveRunner(ctx, id))
}

func (c scaleSetCalls) openSession(ctx context.Context, scaleSetID int, owner string) (*sessionCalls, error) {
	client, err := c.client.MessageSessionClient(ctx, scaleSetID, owner)
	if err != nil {
		return nil, hideDetails(err)
	}
	return &sessionCalls{client}, nil
}

// sessionCalls has the calls of an open session, like scaleSetCalls.
type sessionCalls struct {
	client *scaleset.MessageSessionClient
}

func (c *sessionCalls) GetMessage(ctx context.Context, lastMessageID, maxCapacity int) (*scaleset.RunnerScaleSetMessage, error) {
	return withoutDetailsIn(c.client.GetMessage(ctx, lastMessageID, maxCapacity))
}

func (c *sessionCalls) DeleteMessage(ctx context.Context, messageID int) error {
	return hideDetails(c.client.DeleteMessage(ctx, messageID))
}

func (c *sessionCalls) AcquireJobs(ctx context.Context, requestIDs []int64) ([]int64, error) {
	return withoutDetailsIn(c.client.AcquireJobs(ctx, requestIDs))
}

func (c *sessionCalls) Session() scaleset.RunnerScaleSetSession { return c.client.Session() }

func (c *sessionCalls) Close(ctx context.Context) error { return hideDetails(c.client.Close(ctx)) }
