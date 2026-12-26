package github

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/actions/scaleset"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics/metricstest"
)

type roundTripFunc func(r *http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestEndpointName(t *testing.T) {
	tests := []struct{ url, want string }{
		{"https://api.github.com/app/installations/7/access_tokens", "access_token"},
		{"https://api.github.com/orgs/o/actions/runners/registration-token", "registration_token"},
		{"https://ghes/api/v3/repos/o/r/actions/runners/registration-token", "registration_token"},
		{"https://api.github.com/actions/runner-registration", "runner_registration"},
		{"https://api.github.com/orgs/o/actions/runners/42", "runners"},
		{"https://api.github.com/repos/o/sessions/actions/runners/42", "runners"},
		{"https://actions/x/_apis/distributedtask/pools/0/agents?agentName=a", "runners"},
		{"https://actions/x/_apis/runtime/runnerscalesets?name=a", "scale_sets"},
		{"https://actions/x/_apis/runtime/runnerscalesets/1", "scale_sets"},
		{"https://actions/x/_apis/runtime/runnerscalesets/1/sessions/8c1f", "sessions"},
		{"https://actions/x/_apis/runtime/runnerScaleSets/1/messages/3?sessionId=8c1f", "messages"},
		{"https://actions/x/_apis/runtime/runnerscalesets/1/acquirejobs", "acquire_jobs"},
		{"https://actions/x/_apis/runtime/runnerscalesets/1/generatejitconfig", "jit_config"},
		{"https://api.github.com/rate_limit", "rate_limit"},
		{"https://ghes/api/v3/rate_limit", "rate_limit"},
		{"https://actions/something/else/8c1f", "other"},
	}
	for _, tt := range tests {
		r, err := http.NewRequest(http.MethodGet, tt.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := endpointName(r); got != tt.want {
			t.Errorf("%s: expected %s, got %s", tt.url, tt.want, got)
		}
		r.Header.Set(scaleset.HeaderScaleSetMaxCapacity, "1")
		if got := endpointName(r); got != "messages" {
			t.Errorf("%s: expected a poll for messages, got %s", tt.url, got)
		}
	}
}

func TestTransportPassesResults(t *testing.T) {
	resp, wantErr := &http.Response{StatusCode: http.StatusTeapot}, errors.New("refused")
	m := metrics.New()
	tr := &instrumentedTransport{metrics: m, next: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodDelete {
			return nil, wantErr
		}
		return resp, nil
	})}
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		r, err := http.NewRequest(method, "https://api.github.com/orgs/o/actions/runners/42", nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := tr.RoundTrip(r)
		if method == http.MethodGet && (got != resp || err != nil) {
			t.Errorf("Expected the same response, got %v, %v", got, err)
		}
		if method == http.MethodDelete && (got != nil || err != wantErr) {
			t.Errorf("Expected the same error, got %v, %v", got, err)
		}
	}
	metricstest.Gather(t, m).Check(t, "arvm_", metricstest.Series{
		`arvm_github_requests_total{code="418",endpoint="runners",method="GET"}`:      1,
		`arvm_github_requests_total{code="error",endpoint="runners",method="DELETE"}`: 1,
	})
}

// TestClientCountsRequests covers the client for the GitHub API. The end-to-end
// test in pkg/client covers the one for scale sets.
func TestClientCountsRequests(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rest := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusNoContent, ""
		if strings.HasSuffix(r.URL.Path, "/access_tokens") {
			status, body = http.StatusCreated, `{"token":"t","expires_at":"2100-01-01T00:00:00Z"}`
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
	})

	m := metrics.New()
	c, err := newClient(config.GitHubConfig{
		AppID:          1,
		InstallationID: 2,
		PrivateKey:     string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
		Scope:          config.ScopeConfig{Type: "organization", Name: "o"},
	}, &http.Client{Transport: rest}, &http.Client{}, m, logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	for id := range int64(2) {
		if err := c.RemoveRunner(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	metricstest.Gather(t, m).Check(t, "arvm_", metricstest.Series{
		`arvm_github_requests_total{code="201",endpoint="access_token",method="POST"}`: 1,
		`arvm_github_requests_total{code="204",endpoint="runners",method="DELETE"}`:    2,
	})
}
