package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/actions/scaleset"
	"github.com/google/go-github/v60/github"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
)

func TestHideDetails(t *testing.T) {
	const failed = `request POST https://a.example/x failed(status="200 OK", activity_id="a)\"b"): `
	const invalid = `request POST https://a.example/x failed(status="200 OK", activity_id="a)\"b"): GitHub sent an invalid answer`
	for _, tt := range []struct{ name, text, want string }{
		{"normal error", `failed to read /var/lib/arvm/x at 3f786850e387550fdab836ed7e6dc881de23001b: see https://a.example:8443/docs/page`, ""},
		{"address with a colon", `GET https://a.example/x: 404 Not Found []`, ""},
		{"error status", `request GET https://a.example/x failed(status="502 Bad Gateway"): unexpected status code: 502: "text"`, ""},
		{"not an address", `could not read "x?y": what? #1 a@b`, ""},

		{"quoted", `Get "https://a.example/x?sig=secret#secret": EOF`, `Get "https://a.example/x": EOF`},
		{"quotes in the query", `Get "https://a.example/x?a=\"secret secret\" secret": EOF`, `Get "https://a.example/x": EOF`},
		{"password", `Get "https://secret:***@a.example/x@y": EOF`, `Get "https://a.example/x@y": EOF`},
		{"without a path", `Get "http://secret:secret@a.example?secret": EOF`, `Get "http://a.example": EOF`},
		{"REST status", `GET https://secret:secret@a.example/x?a=secret secret: 400 no []`, `GET https://a.example/x: 400 no []`},
		{"scale set status", `request GET https://a.example/x?a=secret secret failed(status="400 Bad Request"): no`, `request GET https://a.example/x failed(status="400 Bad Request"): no`},
		{"scale set without an answer", `request GET https://a.example/x?secret failed: Get "https://a.example/y?secret": EOF`, `request GET https://a.example/x failed: Get "https://a.example/y": EOF`},
		{"in a text", `when fetching https://a.example/x?secret`, `when fetching https://a.example/x`},
		{"fragment", `see https://a.example/x#secret: no`, `see https://a.example/x: no`},
		{"invalid address", `queue: parse "https://a:secret/b@c": invalid port ":secret" after host`, `queue: invalid address`},
		{"header", `Get "https://a.example": broken: malformed MIME header line: "Location: /x?a=\"secret\x01"`, `Get "https://a.example": broken: malformed MIME header line`},
		{"header without a colon", `malformed MIME header: missing colon: "secret"`, `malformed MIME header: missing colon`},
		{"status line", `malformed HTTP response "secret"`, `malformed HTTP response`},

		{"invalid answer", "a: " + failed + "failed to decode x: invalid character: \"secret\n secret", "a: " + invalid},
		{"answer with an error type", failed + "runner exists: secret", invalid},
		{"answer cut off", failed + "failed to read the response body: unexpected EOF: unknown error", ""},
		{"timeout", failed + "failed to send request: failed to read the response body: context deadline exceeded", ""},
		{"message type", failed + "failed to parse message response: unsupported message type: x: unknown error", ""},
		{"two scale sets", failed + `multiple runner scale sets found with name "x"`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := errors.New(tt.text)
			got := hideDetails(err)
			if tt.want == "" {
				if got != err {
					t.Errorf("Expected the same error, got %s", got)
				}
				return
			}
			if got.Error() != tt.want {
				t.Errorf("Expected %s, got %s", tt.want, got)
			}
			if !errors.Is(got, err) {
				t.Error("Expected the original error to be found")
			}
		})
	}
	if hideDetails(nil) != nil {
		t.Error("Expected no error")
	}
}

// clientWith returns a client whose requests f answers, or a if f returns nil.
func (a *redirectedAPI) clientWith(t *testing.T, f func(r *http.Request) (*http.Response, error)) *Client {
	t.Helper()
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if resp, err := f(r); resp != nil || err != nil {
			return resp, err
		}
		return a.RoundTrip(r)
	})
	cfg := testOrg
	cfg.AppID, cfg.InstallationID, cfg.PrivateKey = 1, 2, testPrivateKey(t)
	c, err := newClient(cfg, &http.Client{Transport: transport}, &http.Client{Transport: transport}, metrics.New(), logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func textAnswer(r *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status, Status: http.StatusText(status), Proto: "HTTP/1.1", ContentLength: -1,
		Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r,
	}
}

func wantNoSecret(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("Expected an error")
	}
	if text := strings.ToLower(err.Error()); strings.Contains(text, "secret") || strings.Contains(text, "c2vjcmv0") {
		t.Errorf("Expected no secret, got %.500s", err)
	}
}

func TestInvalidAnswers(t *testing.T) {
	// Longer than what the JSON decoder reads at once, so that there is a rest
	secret := strings.Repeat("c2VjcmV0", 500)
	jit := func(ctx context.Context, c *Client) error {
		_, err := scaleSetClient{c.scaleSets}.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{}, 1)
		return err
	}
	serve := func(ctx context.Context, c *Client) error {
		_, err := scaleSetClient{c.scaleSets}.OpenSession(ctx, 1, "owner")
		return err
	}
	for _, call := range []struct {
		name, path, field string
		status            int
		do                func(ctx context.Context, c *Client) error
	}{
		{"registration", "/generatejitconfig", "encodedJITConfig", 200, jit},
		{"session of serve", "/sessions", "messageQueueAccessToken", 200, serve},
		{"session of prune", "/sessions", "messageQueueAccessToken", 200, func(ctx context.Context, c *Client) error {
			_, err := c.ScaleSets().OpenSession(ctx, 1)
			return err
		}},
		{"installation token", "/access_tokens", "token", 201, serve},
		{"registration token", "/registration-token", "token", 201, serve},
		{"service token", "/runner-registration", "token", 200, serve},
	} {
		for name, body := range map[string]string{
			"before":     `{x"` + call.field + `":"` + secret + `"}`,
			"inside":     `{"` + call.field + `":"` + secret[:1000] + "\x01" + secret[1000:] + `"}`,
			"after":      `{"` + call.field + `":"` + secret + `"x}` + secret,
			"cut off":    `{"` + call.field + `":"` + secret,
			"wrong type": `{"` + call.field + `":{}} ` + secret,
		} {
			t.Run(call.name+", "+name, func(t *testing.T) {
				c := (&redirectedAPI{}).clientWith(t, func(r *http.Request) (*http.Response, error) {
					if !strings.HasSuffix(r.URL.Path, call.path) {
						return nil, nil
					}
					resp := textAnswer(r, call.status, body)
					resp.Status = map[int]string{200: "200 OK", 201: "201 Created"}[call.status]
					return resp, nil
				})
				err := call.do(t.Context(), c)
				wantNoSecret(t, err)
				if want := map[int]string{200: `(status="200 OK")`, 201: `(status="201 Created")`}[call.status] + ": GitHub sent an invalid answer"; !strings.HasSuffix(err.Error(), want) {
					t.Errorf("Expected %q at the end, got %.500s", want, err)
				}
			})
		}
	}
}

// An open session renews its token when that expires.
func TestInvalidAnswer_RenewedSession(t *testing.T) {
	c := (&redirectedAPI{}).clientWith(t, func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPatch {
			resp := textAnswer(r, 200, `{x"messageQueueAccessToken":"`+strings.Repeat("c2VjcmV0", 500)+`"}`)
			resp.Status = "200 OK"
			return resp, nil
		}
		if strings.HasSuffix(r.URL.Path, "/messages") || strings.HasSuffix(r.URL.Path, "/7") || strings.HasSuffix(r.URL.Path, "/acquirejobs") {
			return textAnswer(r, 401, `{}`), nil
		}
		return nil, nil
	})
	s, err := scaleSetClient{c.scaleSets}.OpenSession(t.Context(), 1, "owner")
	if err != nil {
		t.Fatal(err)
	}
	_, getErr := s.GetMessage(t.Context(), 0, 1)
	_, acquireErr := s.AcquireJobs(t.Context(), []int64{5})
	for _, err := range []error{getErr, acquireErr, s.DeleteMessage(t.Context(), 7)} {
		wantNoSecret(t, err)
		var syntax *json.SyntaxError
		if !strings.HasSuffix(err.Error(), "GitHub sent an invalid answer") || !errors.As(err, &syntax) {
			t.Errorf("Expected an invalid answer and its cause, got %v", err)
		}
	}
}

// After a redirect that arvm followed, an error is about the new address.
func TestErrorsAfterRedirect(t *testing.T) {
	const to = "/moved?sig=secret&b=\"a secret\"#secret"
	errBroken := errors.New("broken")
	for name, call := range map[string]func(ctx context.Context, c *Client) error{
		"REST":       func(ctx context.Context, c *Client) error { _, err := c.GetRunner(ctx, 42); return err },
		"list":       func(ctx context.Context, c *Client) error { _, err := c.ListRunners(ctx); return err },
		"removal":    func(ctx context.Context, c *Client) error { return c.RemoveRunner(ctx, 42) },
		"token":      func(ctx context.Context, c *Client) error { _, err := c.CreateRunnerRegistrationToken(ctx); return err },
		"versions":   func(ctx context.Context, c *Client) error { _, err := c.runnerVersionEnd(ctx, "2.300.0"); return err },
		"scale sets": useScaleSet,
	} {
		for _, status := range []int{0, 400} {
			t.Run(fmt.Sprintf("%s, status %d", name, status), func(t *testing.T) {
				// Without real time, since the client waits between attempts
				synctest.Test(t, func(t *testing.T) {
					reached := false
					c := (&redirectedAPI{}).clientWith(t, func(r *http.Request) (*http.Response, error) {
						switch {
						case r.URL.Path == "/moved":
							reached = true
							if r.URL.Query().Get("sig") != "secret" {
								t.Errorf("Expected the query to be sent, got %q", r.URL.RawQuery)
							}
							if status == 0 {
								return nil, errBroken
							}
							return textAnswer(r, status, `{"message":"no"}`), nil
						case strings.HasSuffix(r.URL.Path, "/access_tokens"),
							name == "scale sets" && !strings.HasSuffix(r.URL.Path, "/generatejitconfig"):
							return nil, nil
						}
						resp := textAnswer(r, 307, "")
						resp.Header.Set("Location", to)
						return resp, nil
					})
					err := call(t.Context(), c)
					wantNoSecret(t, err)
					if !reached {
						t.Errorf("Expected the redirect to be followed, got %v", err)
					}
					var connection *url.Error
					var refused *github.ErrorResponse
					if status == 0 && (!errors.Is(err, errBroken) || !errors.As(err, &connection)) {
						t.Errorf("Expected a connection error, got %v", err)
					}
					hasStatus := errors.Is(err, scaleset.BadRequestError) || errors.As(err, &refused) && refused.Response.StatusCode == 400
					if status == 400 && !hasStatus {
						t.Errorf("Expected the status, got %v", err)
					}
				})
			})
		}
	}
}

// Each call hides the details of its error.
func TestErrors_EveryScaleSetCall(t *testing.T) {
	c := (&redirectedAPI{}).clientWith(t, func(r *http.Request) (*http.Response, error) {
		switch {
		case !strings.Contains(r.URL.Path, "/_apis/"), r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sessions"):
			return nil, nil
		}
		if r.Method == http.MethodGet {
			return nil, fmt.Errorf("broken: %w", &url.Error{Op: "Get", URL: "https://a.example/?secret", Err: io.ErrUnexpectedEOF})
		}
		resp := textAnswer(r, 200, "secret")
		resp.Status = "200 OK"
		return resp, nil
	})
	s, err := c.scaleSets.openSession(t.Context(), 1, "owner")
	if err != nil {
		t.Fatal(err)
	}
	set := &scaleset.RunnerScaleSet{Name: "s"}
	for name, call := range map[string]func(ctx context.Context) error{
		"get":           func(ctx context.Context) error { _, err := c.scaleSets.GetRunnerScaleSet(ctx, 1, "s"); return err },
		"get by ID":     func(ctx context.Context) error { _, err := c.scaleSets.GetRunnerScaleSetByID(ctx, 1); return err },
		"list":          func(ctx context.Context) error { _, err := c.scaleSets.ListRunnerScaleSets(ctx, 1); return err },
		"create":        func(ctx context.Context) error { _, err := c.scaleSets.CreateRunnerScaleSet(ctx, set); return err },
		"update":        func(ctx context.Context) error { _, err := c.scaleSets.UpdateRunnerScaleSet(ctx, 1, set); return err },
		"delete":        func(ctx context.Context) error { return c.scaleSets.DeleteRunnerScaleSet(ctx, 1) },
		"runner":        func(ctx context.Context) error { _, err := c.scaleSets.GetRunnerByName(ctx, "r1"); return err },
		"remove runner": func(ctx context.Context) error { return c.scaleSets.RemoveRunner(ctx, 42) },
		"close":         s.Close,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				err := call(t.Context())
				wantNoSecret(t, err)
				if strings.Contains(err.Error(), "?") {
					t.Errorf("Expected no query, got %v", err)
				}
			})
		})
	}
}

// GitHub chooses the address of the message queue.
func TestErrors_QueueAddress(t *testing.T) {
	for _, tt := range []struct{ name, queue, want string }{
		{"query", testQueue + "?sig=a secret", "GET " + testQueue + " failed"},
		{"password", "https://secret:secret@queue.example.com/messages", "GET " + testQueue + " failed"},
		{"invalid", "https://secret:secret/x@queue.example.com/messages", "invalid address"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := (&redirectedAPI{}).clientWith(t, func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/sessions") {
					return textAnswer(r, 200, `{"sessionId":"6c1f2e9d-7b34-4f0b-8a57-5b0e3c1a92d4","messageQueueUrl":"`+tt.queue+`","messageQueueAccessToken":"q"}`), nil
				}
				if r.URL.Host == "queue.example.com" {
					return textAnswer(r, 400, `{}`), nil
				}
				return nil, nil
			})
			err := useScaleSet(t.Context(), c)
			wantNoSecret(t, err)
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Expected %q, got %v", tt.want, err)
			}
		})
	}
}

// Go refuses a header with control characters, and quotes it.
func TestErrors_ControlCharacterInRedirect(t *testing.T) {
	mux := newScaleSetMux()
	mux.HandleFunc("GET /api/v3/orgs/o/actions/runners/42", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/moved?sig=secret\x01")
		w.WriteHeader(http.StatusTemporaryRedirect)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c, err := NewClient(testConfig(t, srv.URL), metrics.New(), logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.GetRunner(t.Context(), 42)
	wantNoSecret(t, err)
	if !strings.Contains(err.Error(), "malformed MIME header line") {
		t.Errorf("Expected the reason, got %v", err)
	}
}
