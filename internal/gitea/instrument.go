package gitea

import (
	"net/http"
	"regexp"
	"strings"

	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
)

// instrumentedTransport counts the requests that are sent to Gitea.
type instrumentedTransport struct {
	next    http.RoundTripper
	metrics *metrics.Metrics
}

func (t *instrumentedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	// The transport may still use the request after it returned an error
	endpoint, method := endpointName(r), r.Method
	resp, err := t.next.RoundTrip(r)
	code := 0
	if resp != nil {
		code = resp.StatusCode
	}
	t.metrics.GiteaRequest(endpoint, method, code, err)
	return resp, err
}

// endpointPattern matches the end of a path, since what comes before can have the
// names of organizations and repositories.
var endpointPattern = regexp.MustCompile(`/actions/(jobs|runners|runners/registration-token)(/[0-9]+)?$`)

// endpointName returns a fixed name for what a request is about, since paths have
// names and IDs.
func endpointName(r *http.Request) string {
	if strings.HasSuffix(r.URL.Path, registerPath) {
		return "register"
	}
	match := endpointPattern.FindStringSubmatch(r.URL.Path)
	switch {
	case match == nil:
		return "other"
	case match[1] == "runners/registration-token":
		return "registration_token"
	}
	return match[1]
}
