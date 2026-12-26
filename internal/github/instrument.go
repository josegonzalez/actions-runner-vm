package github

import (
	"net/http"
	"strings"

	"github.com/actions/scaleset"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
)

// instrumentedTransport counts the requests that are sent to GitHub.
type instrumentedTransport struct {
	next    http.RoundTripper
	metrics *metrics.Metrics
	waits   *askedWait // Can be nil
	rest    bool       // The answers are for the REST client, see limitTimes
}

func (t *instrumentedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	// The transport may still use the request after it returned an error
	endpoint, method := endpointName(r), r.Method
	resp, err := t.next.RoundTrip(r)
	code := 0
	if resp != nil {
		code = resp.StatusCode
		if t.rest {
			limitTimes(resp.Header)
		}
		t.waits.note(resp)
	}
	t.metrics.GitHubRequest(endpoint, method, code, err)
	return resp, err
}

// endpointName returns a fixed name for what a request is about, since paths
// have IDs and the names of organizations and repositories.
func endpointName(r *http.Request) string {
	// GitHub chooses the address of the message queue
	if r.Header.Get(scaleset.HeaderScaleSetMaxCapacity) != "" {
		return "messages"
	}

	path := strings.ToLower(r.URL.Path)
	for _, e := range []struct{ suffix, name string }{
		{"/access_tokens", "access_token"},
		{"/registration-token", "registration_token"},
		{"/actions/runner-registration", "runner_registration"},
		{"/acquirejobs", "acquire_jobs"},
		{"/generatejitconfig", "jit_config"},
		{"/rate_limit", "rate_limit"},
	} {
		if strings.HasSuffix(path, e.suffix) {
			return e.name
		}
	}
	for _, e := range []struct{ part, name string }{
		{"/releases/tags/", "releases"},
		{"/actions/runners", "runners"},
		{"/pools/0/agents", "runners"},
		{"/messages", "messages"},
		{"/sessions", "sessions"},
		{"/runnerscalesets", "scale_sets"},
	} {
		if strings.Contains(path, e.part) {
			return e.name
		}
	}
	return "other"
}
