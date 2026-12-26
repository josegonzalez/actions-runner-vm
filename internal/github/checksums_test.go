package github

import (
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
)

func TestRunnerChecksums(t *testing.T) {
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	asset := func(arch, digest string) string {
		if digest != "null" {
			digest = `"` + digest + `"`
		}
		return `{"name":"actions-runner-linux-` + arch + `-2.339.1.tar.gz","digest":` + digest + `}`
	}
	note := func(arch, sum string) string {
		return "<!-- BEGIN SHA linux-" + arch + " -->" + sum + "<!-- END SHA linux-" + arch + " -->"
	}
	release := func(notes string, assets ...string) string {
		return `{"body":"` + notes + `","assets":[` + strings.Join(assets, ",") + `]}`
	}
	both := []string{asset("x64", "sha256:"+a), asset("arm64", "sha256:"+b)}
	for name, tt := range map[string]struct {
		status int
		body   string
		want   map[string]string // nil for an error
	}{
		"digest":                    {200, release("", both...), map[string]string{"x64": a, "arm64": b}},
		"both":                      {200, release(note("x64", a)+note("arm64", b), both...), map[string]string{"x64": a, "arm64": b}},
		"upper case":                {200, release(note("x64", strings.ToUpper(a)), asset("x64", "sha256:"+a)), map[string]string{"x64": a}},
		"upper-case digest":         {200, release("", asset("x64", "sha256:"+strings.ToUpper(a))), map[string]string{"x64": a}},
		"marks do not match":        {200, release("<!-- BEGIN SHA linux-x64 -->"+b+"<!-- END SHA linux-arm64 -->", both...), map[string]string{"x64": a, "arm64": b}},
		"only notes":                {200, release(note("x64", a), asset("x64", "null")), map[string]string{"x64": a}},
		"contradiction":             {200, release(note("x64", b), asset("x64", "sha256:"+a)), map[string]string{"x64": a + "," + b}},
		"contradiction in notes":    {200, release(note("x64", b)+note("x64", a), asset("x64", "null")), map[string]string{"x64": b + "," + a}},
		"none":                      {200, release("", asset("x64", "null")), map[string]string{"x64": ""}},
		"other algorithm":           {200, release("", asset("x64", "sha512:"+a+a)), map[string]string{"x64": ""}},
		"cut-off checksum":          {200, release(note("x64", a[1:]), asset("x64", "sha256:"+a[1:])), map[string]string{"x64": ""}},
		"notes without a file":      {200, release(note("arm", a), both...), map[string]string{"x64": a, "arm64": b}},
		"32-bit ARM":                {200, release("", asset("arm", "sha256:"+a)), map[string]string{"arm": a}},
		"other files":               {200, release("", asset("x64", "sha256:"+a), asset("x64-noexternals", "sha256:"+b), `{"name":"actions-runner-linux-x64-2.339.1-noruntime.tar.gz","digest":"sha256:`+b+`"}`, `{"name":"x64-2.339.1.tar.gz","digest":"sha256:`+b+`"}`), map[string]string{"x64": a}},
		"no files":                  {200, release(note("x64", a)), nil},
		"no such version":           {404, `{"message":"Not Found"}`, nil},
		"rate limit":                {403, `{"message":"API rate limit exceeded"}`, nil},
		"redirect to other servers": {302, "", nil},
		"no JSON":                   {200, "<html>", nil},
		"too long":                  {200, release(strings.Repeat("x", maxRESTAnswer), both...), nil},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				answers := answer{status: tt.status, body: tt.body, header: map[string]string{"Location": "https://example.com/"}}
				c, paths, _ := versionClient(t, testOrg, answers)
				got, err := c.RunnerChecksums(t.Context(), "2.339.1")
				if (err != nil) != (tt.want == nil) || !maps.Equal(got, tt.want) {
					t.Errorf("Expected %v, got %v, %v", tt.want, got, err)
				}
				if tt.status >= 400 && !strings.Contains(fmt.Sprint(err), fmt.Sprint(tt.status)) {
					t.Errorf("Expected the status %d as the reason, got %v", tt.status, err)
				}
				if want := "GET /repos/actions/runner/releases/tags/v2.339.1"; len(*paths) != 1 || (*paths)[0] != want {
					t.Errorf("Expected one request %s, got %v", want, *paths)
				}
			})
		})
	}
}

// The request goes to github.com without a token, also with GitHub Enterprise Server.
func TestRunnerChecksums_Request(t *testing.T) {
	cfg := testOrg
	cfg.APIURL = "https://github.example.com/api/v3"
	cfg.AppID, cfg.InstallationID, cfg.PrivateKey = 1, 2, testPrivateKey(t)
	var requests []*http.Request
	rest := &http.Client{Timeout: restTimeout, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests = append(requests, r)
		return &http.Response{StatusCode: 404, Body: http.NoBody, Header: http.Header{}, Request: r}, nil
	})}
	c, err := newClient(cfg, rest, &http.Client{}, metrics.New(), logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.RunnerChecksums(t.Context(), "2.339.1"); err == nil {
		t.Error("Expected an error")
	}
	if len(requests) != 1 || requests[0].URL.Host != "api.github.com" || requests[0].URL.Scheme != "https" || requests[0].Header.Get("Authorization") != "" {
		t.Errorf("Expected one request to api.github.com without a token, got %v", requests)
	}
	if _, limited := requests[0].Context().Deadline(); !limited {
		t.Error("Expected a time limit")
	}
	if got := endpointName(requests[0]); got != "releases" {
		t.Errorf("Expected the endpoint releases, got %s", got)
	}
}
