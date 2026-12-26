package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/actions/scaleset"
	"github.com/google/go-github/v60/github"
)

// maxErrorText limits the text of an error in bytes. An answer that it contains can
// be a whole web page, and looking for addresses takes longer the longer it is.
const maxErrorText = 4 << 10

const (
	// The end of a text in quotes can be missing if the text was cut
	quoted  = `"(?:[^"\\]|\\.)*(?:"|\\?$)`
	methods = `(?:GET|HEAD|POST|PUT|PATCH|DELETE)`
)

var (
	// answerRe matches the scale set client's description of a request that GitHub
	// answered with success, and the reason why it still failed.
	answerRe = regexp.MustCompile(`(?s)( failed\(status="2[0-9]{2}(?:[^"\\]|\\.)*"(?:, [a-z_]+=` + quoted + `)*\)): (.*)`)
	// safeReasonRe matches the reasons that come without the answer.
	safeReasonRe = regexp.MustCompile(`^(failed to (send request|(read|close) the response body): |failed to parse message response: unsupported |multiple runner )`)
	// headerRe matches the errors of net/http that quote a line of an answer.
	headerRe = regexp.MustCompile(`(?s)(malformed (?:MIME|HTTP) [A-Za-z :]*[A-Za-z]|(?:bad|invalid empty) Content-Length|multiple Content-Length headers; got` +
		`|(?:unsupported transfer encoding|too many transfer encodings)|(?:bad trailer|invalid Trailer) key):? (?:` + quoted + `|\[` + quoted + `(?: ` + quoted + `)*\]?)`)
	// parseRe matches the error about an invalid address, whose reason can quote a
	// part of it too, and timeRe the one about an invalid time.
	parseRe = regexp.MustCompile(`(?s)parse ` + quoted + `(?:: .*|$)`)
	timeRe  = regexp.MustCompile(`(?s)parsing time ` + quoted + `.*`)
	// bodyRe matches the content of an error answer that is no JSON, such as a web
	// page, and bodyAddressRe an address in it. Scripts can write its slashes and
	// other characters with backslashes, which the quotes double.
	bodyRe        = regexp.MustCompile(`(?s)failed to unmarshal error response body: ` + quoted)
	bodyAddressRe = regexp.MustCompile(`https?:\\*/\\*/(?:[^\s"\\<]|\\+(?:/|[ux][0-9A-Fa-f]{2}))*`)
	escapedRe     = regexp.MustCompile(`\\+/`)
	// slashesRe matches the slashes before a host.
	slashesRe = regexp.MustCompile(`:\\*/\\*/`)
	// addressRe matches the addresses of requests, as net/http and both clients
	// describe them, whatever they look like, and other addresses with http.
	addressRe = regexp.MustCompile(`(?s)(?:Get|Head|Post|Put|Patch|Delete) "(?:[^"\\]|\\.)*(?:": |":$|"?\\?$)` +
		`|"https?://(?:[^"\\]|\\.)*(?:"|\\?$)` +
		`|request ` + methods + ` .*?(?: failed[(:]|$)` +
		`|` + methods + ` https?://.*?(?: failed[(:]|: [0-9]{3} |$)` +
		`|https?:\\*/\\*/\S*`)
	// addressStartRe and addressEndRe match what is not part of the address in a
	// match of addressRe.
	addressStartRe = regexp.MustCompile(`^(?:request )?(?:[A-Z][A-Za-z]* )?"?`)
	addressEndRe   = regexp.MustCompile(`(?:": ?|"| failed[(:]|: [0-9]{3} |:)$`)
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
// a signature or a runner's configuration: all of a request's address but its
// scheme, host and path, and the content of successful answers that cannot be read.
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
	if len(text) <= maxErrorText {
		return cleanText(text)
	}
	text = strings.ToValidUTF8(text[:maxErrorText], "")
	// A part of an address could be a password, whose end would be missing
	word := strings.LastIndexAny(text, " \n") + 1
	if m := slashesRe.FindStringIndex(text[word:]); m != nil {
		text = text[:word+m[0]]
	}
	text = cleanText(text)
	if strings.HasSuffix(text, errInvalidAnswer.Error()) {
		return text
	}
	return text + "... (the rest was cut)"
}

func cleanText(text string) string {
	if m := answerRe.FindStringSubmatchIndex(text); m != nil && !safeReasonRe.MatchString(text[m[4]:]) {
		text = text[:m[3]] + ": " + errInvalidAnswer.Error()
	}
	var clean strings.Builder
	done := 0
	for _, body := range bodyRe.FindAllStringIndex(text, -1) {
		clean.WriteString(cleanDescription(text[done:body[0]]))
		clean.WriteString(bodyAddressRe.ReplaceAllStringFunc(text[body[0]:body[1]], shortBodyAddress))
		done = body[1]
	}
	clean.WriteString(cleanDescription(text[done:]))
	return clean.String()
}

// cleanDescription cleans everything but the content of a web page.
func cleanDescription(text string) string {
	text = headerRe.ReplaceAllString(text, "$1")
	text = parseRe.ReplaceAllString(text, "invalid address")
	text = timeRe.ReplaceAllString(text, "invalid time")
	return addressRe.ReplaceAllStringFunc(text, func(match string) string {
		start := addressStartRe.FindString(match)
		match = match[len(start):]
		end := addressEndRe.FindString(match)
		return start + shortAddress(strings.TrimSuffix(match, end)) + end
	})
}

// shortAddress returns the scheme, host and path of an address.
func shortAddress(address string) string {
	scheme, rest, _ := strings.Cut(address, "://")
	if scheme != "http" && scheme != "https" {
		return "(invalid address)"
	}
	if i := strings.IndexAny(rest, "?#"); i >= 0 {
		rest = rest[:i]
	}
	host, path, hasPath := strings.Cut(rest, "/")
	host = host[strings.LastIndex(host, "@")+1:]
	if hasPath {
		host += "/"
	}
	return scheme + "://" + host + path
}

// shortBodyAddress is shortAddress for a match of bodyAddressRe.
func shortBodyAddress(address string) string {
	address = escapedRe.ReplaceAllString(address, "/")
	// Any other character with a backslash can stand for the start of the query
	address, _, _ = strings.Cut(address, `\`)
	return shortAddress(address)
}

// withoutQuery removes the queries of addresses from the text of an error. In an
// address that GitHub chose, they can look like the end of the address.
func withoutQuery(err error, addresses ...string) error {
	text := err.Error()
	for _, address := range addresses {
		u, parseErr := url.Parse(address)
		if parseErr != nil || u.RawQuery == "" {
			continue
		}
		inQuotes := strconv.Quote("?" + u.RawQuery)
		text = strings.ReplaceAll(text, "?"+u.RawQuery, "")
		text = strings.ReplaceAll(text, inQuotes[1:len(inQuotes)-1], "")
	}
	if text == err.Error() {
		return err
	}
	return &detailError{text, err}
}

var errInvalidAnswer = errors.New("GitHub sent an invalid answer")

// safely makes a call of the scale set client and hides the details of its error.
// The client panics if some fields are missing in an answer.
func safely[T any](call func() (T, error)) (result T, err error) {
	defer func() {
		if p := recover(); p != nil {
			var none T
			result, err = none, fmt.Errorf("%w: %v", errInvalidAnswer, p)
		}
	}()
	result, err = call()
	return result, hideDetails(err)
}

func safelyDo(call func() error) error {
	_, err := safely(func() (struct{}, error) { return struct{}{}, call() })
	return err
}

// rest calls the REST API. All its requests are sent with this method, so that
// their errors have no secrets, and that an invalid answer does not crash arvm.
func (c *Client) rest(call func(api *github.Client) error) error {
	return safelyDo(func() error {
		err := call(c.client)
		if cannotRead(err) {
			return invalidAnswer(err)
		}
		return err
	})
}

// get is rest for a GET request, whose path is in the error about an invalid answer.
func (c *Client) get(path string, call func(api *github.Client) error) error {
	err := c.rest(call)
	var named *url.Error // Has the address of the request
	if errors.Is(err, errInvalidAnswer) && !errors.As(err, &named) {
		return fmt.Errorf("GET %s: %w", shortAddress(c.client.BaseURL.String()+path), err)
	}
	return err
}

// cannotRead reports whether an error is about the content of an answer with
// success. Errors of the request itself can have such a cause too.
func cannotRead(err error) bool {
	var request *url.Error
	if errors.As(err, &request) {
		return false
	}
	var syntax *json.SyntaxError
	var kind *json.UnmarshalTypeError
	var date *time.ParseError
	return errors.As(err, &syntax) || errors.As(err, &kind) || errors.As(err, &date) || errors.Is(err, io.ErrUnexpectedEOF)
}

// invalidAnswer returns errInvalidAnswer for the error of reading an answer. The
// text does not have the reason, which can quote the answer.
func invalidAnswer(err error) error {
	return &detailError{errInvalidAnswer.Error(), fmt.Errorf("%w: %w", errInvalidAnswer, err)}
}

// scaleSetCalls has the calls of the scale set client that arvm uses. It does not
// embed the client, so that no error can bypass hideDetails.
type scaleSetCalls struct {
	client *scaleset.Client
}

func (c scaleSetCalls) GetRunnerScaleSet(ctx context.Context, runnerGroupID int, name string) (*scaleset.RunnerScaleSet, error) {
	return safely(func() (*scaleset.RunnerScaleSet, error) { return c.client.GetRunnerScaleSet(ctx, runnerGroupID, name) })
}

func (c scaleSetCalls) GetRunnerScaleSetByID(ctx context.Context, id int) (*scaleset.RunnerScaleSet, error) {
	return safely(func() (*scaleset.RunnerScaleSet, error) { return c.client.GetRunnerScaleSetByID(ctx, id) })
}

func (c scaleSetCalls) ListRunnerScaleSets(ctx context.Context, runnerGroupID int) ([]scaleset.RunnerScaleSet, error) {
	return safely(func() ([]scaleset.RunnerScaleSet, error) { return c.client.ListRunnerScaleSets(ctx, runnerGroupID) })
}

func (c scaleSetCalls) CreateRunnerScaleSet(ctx context.Context, set *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	return safely(func() (*scaleset.RunnerScaleSet, error) { return c.client.CreateRunnerScaleSet(ctx, set) })
}

func (c scaleSetCalls) UpdateRunnerScaleSet(ctx context.Context, id int, set *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	return safely(func() (*scaleset.RunnerScaleSet, error) { return c.client.UpdateRunnerScaleSet(ctx, id, set) })
}

func (c scaleSetCalls) DeleteRunnerScaleSet(ctx context.Context, id int) error {
	return safelyDo(func() error { return c.client.DeleteRunnerScaleSet(ctx, id) })
}

func (c scaleSetCalls) GenerateJitRunnerConfig(ctx context.Context, setting *scaleset.RunnerScaleSetJitRunnerSetting, scaleSetID int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	return safely(func() (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
		return c.client.GenerateJitRunnerConfig(ctx, setting, scaleSetID)
	})
}

func (c scaleSetCalls) GetRunnerByName(ctx context.Context, name string) (*scaleset.RunnerReference, error) {
	return safely(func() (*scaleset.RunnerReference, error) { return c.client.GetRunnerByName(ctx, name) })
}

func (c scaleSetCalls) RemoveRunner(ctx context.Context, id int64) error {
	return safelyDo(func() error { return c.client.RemoveRunner(ctx, id) })
}

func (c scaleSetCalls) openSession(ctx context.Context, scaleSetID int, owner string) (*sessionCalls, error) {
	client, err := safely(func() (*scaleset.MessageSessionClient, error) {
		return c.client.MessageSessionClient(ctx, scaleSetID, owner)
	})
	if err != nil {
		return nil, err
	}
	return &sessionCalls{client}, nil
}

// sessionCalls has the calls of an open session, like scaleSetCalls.
type sessionCalls struct {
	client *scaleset.MessageSessionClient
}

// do makes a call. The session can get a new address during it.
func (c *sessionCalls) do(call func() error) error {
	return safelyDo(func() error {
		address := c.client.Session().MessageQueueURL
		if err := call(); err != nil {
			return withoutQuery(err, address, c.client.Session().MessageQueueURL)
		}
		return nil
	})
}

func (c *sessionCalls) GetMessage(ctx context.Context, lastMessageID, maxCapacity int) (message *scaleset.RunnerScaleSetMessage, err error) {
	err = c.do(func() (err error) {
		message, err = c.client.GetMessage(ctx, lastMessageID, maxCapacity)
		return err
	})
	return message, err
}

func (c *sessionCalls) DeleteMessage(ctx context.Context, messageID int) error {
	return c.do(func() error { return c.client.DeleteMessage(ctx, messageID) })
}

func (c *sessionCalls) AcquireJobs(ctx context.Context, requestIDs []int64) (ids []int64, err error) {
	err = c.do(func() (err error) {
		ids, err = c.client.AcquireJobs(ctx, requestIDs)
		return err
	})
	return ids, err
}

func (c *sessionCalls) Close(ctx context.Context) error {
	return c.do(func() error { return c.client.Close(ctx) })
}

func (c *sessionCalls) Session() scaleset.RunnerScaleSetSession { return c.client.Session() }
