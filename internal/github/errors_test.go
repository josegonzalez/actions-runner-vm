package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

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
		{"length", `Get "https://a.example": broken: bad Content-Length "secret"`, `Get "https://a.example": broken: bad Content-Length`},
		{"lengths", `http: message cannot contain multiple Content-Length headers; got ["1" "secret \"x"]: end`, `http: message cannot contain multiple Content-Length headers; got: end`},
		{"encoding", `unsupported transfer encoding: "secret"`, `unsupported transfer encoding`},
		{"encodings", `too many transfer encodings: ["a" "secret"]`, `too many transfer encodings`},
		{"trailer", `bad trailer key "secret"`, `bad trailer key`},
		{"time", `could not get a token: parsing time "\"secret\"" as "2006": cannot parse "secret" as "2006"`, `could not get a token: invalid time`},
		{"other scheme", `request GET secret:secret?secret failed: failed to send request: Get "secret:secret?secret": unsupported protocol scheme "x"`, `request GET (invalid address) failed: failed to send request: Get "(invalid address)": unsupported protocol scheme "x"`},
		{"other scheme with a password", `Delete "ftp://a:secret@b/x": no`, `Delete "(invalid address)": no`},
		{"no scheme", `request DELETE //a:secret@b/x?secret failed(status="400 Bad Request"): no`, `request DELETE (invalid address) failed(status="400 Bad Request"): no`},
		{"web page", `request GET https://a.example/x?secret failed(status="502 Bad Gateway"): invalid character '<': failed to unmarshal error response body: "<a href=\"https://b.example/c?secret=1\">x</a> <p>What? #1: https://b.example#secret</p> no server"`,
			`request GET https://a.example/x failed(status="502 Bad Gateway"): invalid character '<': failed to unmarshal error response body: "<a href=\"https://b.example/c\">x</a> <p>What? #1: https://b.example</p> no server"`},
		{"web page with escaped slashes", `failed to unmarshal error response body: "{\"a\":\"https:\\/\\/b.example\\/c?secret\\/secret\",\"b\":\"http:\\/\\/secret:secret@b.example\",\"c\":1}"`,
			`failed to unmarshal error response body: "{\"a\":\"https://b.example/c\",\"b\":\"http://b.example\",\"c\":1}"`},
		{"web page with escaped characters", `failed to unmarshal error response body: "x='https://b.example/c?a=1\\u0026secret' y='https:\\/\\/b.example\\/c\\u003fsecret\\x26secret' z"`,
			`failed to unmarshal error response body: "x='https://b.example/c y='https://b.example/c z"`},
		{"escaped slashes elsewhere", `see https:\/\/a.example\/x?secret now`, `see (invalid address) now`},
		{"end of an address", `Get "secret:secret?secret":`, `Get "(invalid address)":`},
		{"end of an address with http", `Get "https://a.example/x?secret":`, `Get "https://a.example/x":`},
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
	const to = "/moved?sig=secret&b=\"a secret\" failed(secret: 404 secret#secret"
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
func TestErrors_EveryCall(t *testing.T) {
	c := (&redirectedAPI{}).clientWith(t, func(r *http.Request) (*http.Response, error) {
		switch {
		case !strings.Contains(r.URL.Path, "/_apis/") && r.URL.Host != "queue.example.com" && !strings.HasSuffix(r.URL.Path, "/runners"),
			r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sessions") && !strings.Contains(r.URL.Path, "/2/"):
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
		"open session":  func(ctx context.Context) error { _, err := c.scaleSets.openSession(ctx, 2, "owner"); return err },
		"JIT config": func(ctx context.Context) error {
			_, err := c.scaleSets.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{}, 1)
			return err
		},
		"get message":    func(ctx context.Context) error { _, err := s.GetMessage(ctx, 0, 1); return err },
		"delete message": func(ctx context.Context) error { return s.DeleteMessage(ctx, 7) },
		"acquire jobs":   func(ctx context.Context) error { _, err := s.AcquireJobs(ctx, []int64{5}); return err },
		"close":          s.Close,
		"REST":           func(ctx context.Context) error { _, err := c.ListRunners(ctx); return err },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				err := call(t.Context())
				wantNoSecret(t, err)
				if hidden, ok := err.(*detailError); !ok || strings.Contains(err.Error(), "?") {
					t.Errorf("Expected an error of hideDetails without a query, got %T %v", hidden, err)
				}
			})
		})
	}
}

// GitHub chooses the address of the message queue.
func TestErrors_QueueAddress(t *testing.T) {
	for _, tt := range []struct{ name, queue, want string }{
		{"query", testQueue + "?sig=a secret", "GET " + testQueue + " failed"},
		{"query like the end of an address", testQueue + `?a failed(secret: 404 secret \"secret`, "GET " + testQueue + ` failed(status="400 Bad Request")`},
		{"another scheme", "secret:secret?secret", "GET (invalid address) failed"},
		{"password", "https://secret:secret@queue.example.com/messages", "GET " + testQueue + " failed"},
		{"invalid", "https://secret:secret/x@queue.example.com/messages", "invalid address"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := (&redirectedAPI{}).clientWith(t, func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/sessions") {
					return textAnswer(r, 200, `{"sessionId":"6c1f2e9d-7b34-4f0b-8a57-5b0e3c1a92d4","messageQueueUrl":"`+tt.queue+`","messageQueueAccessToken":"q"}`), nil
				}
				if r.URL.Host == "queue.example.com" {
					resp := textAnswer(r, 400, `{}`)
					resp.Status = "400 Bad Request"
					return resp, nil
				}
				if !strings.HasPrefix(r.URL.Scheme, "http") {
					return nil, errors.New("unsupported")
				}
				return nil, nil
			})
			// Another scheme is tried again, like a broken connection
			synctest.Test(t, func(t *testing.T) {
				err := useScaleSet(t.Context(), c)
				wantNoSecret(t, err)
				if !strings.Contains(err.Error(), tt.want) {
					t.Errorf("Expected %q, got %v", tt.want, err)
				}
				if answered := strings.HasSuffix(strings.Split(tt.want, " failed")[0], testQueue); errors.Is(err, scaleset.BadRequestError) != answered {
					t.Errorf("Expected the kind of the error to be found: %v, got %v", answered, err)
				}
			})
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

// An error answer can be large, and its text must not take long.
func TestHideDetails_LargeText(t *testing.T) {
	const size = 1 << 20
	for name, part := range map[string]string{
		"requests":          "GET https://a.example/x ",
		"described":         "request GET https://a.example/x ",
		"open quotes":       `Get "https://a.example/x `,
		"quotes":            `"`,
		"escaped quotes":    `\"https://a.example/x?y=`,
		"one word":          "https://a.example",
		"headers":           `malformed MIME header `,
		"successful answer": ` failed(status="200`,
		"web page":          `<p class="a">Some text with a <a href="https://a.example/x?y=1">link</a></p>`,
	} {
		t.Run(name, func(t *testing.T) {
			text := strings.Repeat(part, size/len(part))
			start := time.Now()
			got := hideDetails(errors.New(`request GET https://a.example/y failed(status="502 Bad Gateway"): reason: ` + text)).Error()
			if took := time.Since(start); took > time.Second {
				t.Errorf("Expected a short time, got %s", took)
			}
			if len(got) > maxErrorText+100 || !strings.HasPrefix(got, `request GET https://a.example/y failed(status="502 Bad Gateway"): reason: `) || !strings.HasSuffix(got, "(the rest was cut)") {
				t.Errorf("Expected the start of the text and that it was cut, got %d bytes: %.200s", len(got), got)
			}
		})
	}
	// The end of the password is not in the text anymore
	password := "a " + strings.Repeat("x", maxErrorText-40) + " https://user:secret" + strings.Repeat("secret", 10) + "@a.example/"
	if got := hideDetails(errors.New(password)).Error(); strings.Contains(got, "secret") {
		t.Errorf("Expected no part of the password, got the end %q", got[len(got)-60:])
	}
}

// Wherever the text is cut, nothing of an address is left that could be secret.
func TestHideDetails_CutAnywhere(t *testing.T) {
	for _, address := range []string{
		`Get "ZZ:ZZ?ZZ": EOF`,
		`Get "https://ZZ:ZZ@a.example/x?ZZ \"ZZ": EOF`,
		`GET https://a.example/x?ZZ ZZ: 404 no`,
		`request GET //a:ZZ@b/x?ZZ failed(status="400 Bad Request"): no`,
		`request GET https://a:ZZ@b/x?ZZ failed: Get "https://a:ZZ@b/x?ZZ": EOF`,
		`parse "https://a:ZZ/b@c": invalid port ":ZZ" after host`,
		`failed to unmarshal error response body: "<a href=\"https://a:ZZ@b/c?ZZ\">x</a>"`,
		`failed to unmarshal error response body: "{\"a\":\"https:\\/\\/a:ZZ@b\\/c?ZZ\\u0026ZZ\"}"`,
	} {
		for end := range len(address) + 1 {
			text := strings.Repeat("a", maxErrorText-end-1) + " " + address + strings.Repeat(" b", 100)
			if got := hideDetails(errors.New(text)).Error(); strings.Contains(got, "Z") {
				t.Errorf("Expected nothing of %q cut at %d, got the end %q", address, end, got[maxErrorText-end-1:])
			}
		}
	}
}

func TestScaleSet_LargeErrorAnswer(t *testing.T) {
	body := &endless{start: strings.NewReader("no")}
	c := (&redirectedAPI{}).clientWith(t, func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/generatejitconfig") {
			return nil, nil
		}
		resp := textAnswer(r, 400, "")
		// Has an end, so that the test ends without a limit too
		resp.Body = io.NopCloser(io.LimitReader(body, 3*maxRESTAnswer))
		return resp, nil
	})
	_, err := c.scaleSets.GenerateJitRunnerConfig(t.Context(), &scaleset.RunnerScaleSetJitRunnerSetting{}, 1)
	if !errors.Is(err, scaleset.BadRequestError) || body.read > maxRESTAnswer {
		t.Errorf("Expected an error after at most %d bytes, got %.200v after %d", maxRESTAnswer, err, body.read)
	}
}

// The scale set client panics without these fields.
func TestAnswerWithoutToken(t *testing.T) {
	for name, call := range map[string]func(c *Client) error{
		"list": func(c *Client) error {
			_, err := scaleSetClient{c.scaleSets}.ListRunnerScaleSets(t.Context(), 1)
			return err
		},
		"serve": func(c *Client) error {
			_, err := scaleSetClient{c.scaleSets}.OpenSession(t.Context(), 1, "owner")
			return err
		},
		"JIT": func(c *Client) error {
			_, err := scaleSetClient{c.scaleSets}.GenerateJitRunnerConfig(t.Context(), nil, 1)
			return err
		},
		"runner": func(c *Client) error { _, err := c.RunnerExists(t.Context(), "r1"); return err },
		"prune":  func(c *Client) error { _, err := c.ScaleSets().OpenSession(t.Context(), 1); return err },
		"delete": func(c *Client) error { return c.ScaleSets().DeleteRunnerScaleSet(t.Context(), 1) },
	} {
		t.Run(name, func(t *testing.T) {
			missing := true
			c := (&redirectedAPI{}).clientWith(t, func(r *http.Request) (*http.Response, error) {
				if missing && strings.HasSuffix(r.URL.Path, "/registration-token") {
					return textAnswer(r, 201, `{}`), nil
				}
				return nil, nil
			})
			// Twice, since the client must not stay locked
			for range 2 {
				if err := call(c); !errors.Is(err, errInvalidAnswer) || !strings.Contains(err.Error(), "GitHub sent an invalid answer") {
					t.Errorf("Expected an invalid answer, got %v", err)
				}
			}
			missing = false
			if err := call(c); errors.Is(err, errInvalidAnswer) {
				t.Errorf("Expected the client to work again, got %v", err)
			}
		})
	}
}

// The library that gets the installation token panics if the answer is null.
func TestInvalidInstallationToken(t *testing.T) {
	for _, body := range []string{"null", "{}", ""} {
		for name, call := range map[string]func(c *Client) error{
			"runner": func(c *Client) error { _, err := c.GetRunner(t.Context(), 42); return err },
			"registration token": func(c *Client) error {
				_, err := c.CreateRunnerRegistrationToken(t.Context())
				return err
			},
		} {
			t.Run(fmt.Sprintf("%s %q", name, body), func(t *testing.T) {
				invalid := true
				c := (&redirectedAPI{}).clientWith(t, func(r *http.Request) (*http.Response, error) {
					switch {
					case strings.HasSuffix(r.URL.Path, "/access_tokens") && invalid:
						return textAnswer(r, 201, body), nil
					case strings.HasSuffix(r.URL.Path, "/access_tokens"):
						return textAnswer(r, 201, `{"token":"t","expires_at":"2100-01-01T00:00:00Z"}`), nil
					case r.Header.Get("Authorization") == "token t":
						return textAnswer(r, 200, `{"id":42,"token":"r"}`), nil
					}
					return textAnswer(r, 401, `{"message":"Bad credentials"}`), nil // As GitHub without a token
				})
				// Twice, since the client must not stay locked
				for range 2 {
					err := call(c)
					if err == nil || errors.Is(err, errInvalidAnswer) != (body == "null") {
						t.Errorf("Expected an error, got %v", err)
					}
				}
				invalid = false
				if err := call(c); err != nil {
					t.Errorf("Expected the next request to work, got %v", err)
				}
			})
		}
	}
}

// net/http logs data after the end of an answer by itself.
func TestAnswerLongerThanItsLength(t *testing.T) {
	const valid = `{"runner":{"id":42},"encodedJITConfig":"x"}`
	for _, tt := range []struct{ name, answer string }{
		{"short length", "200 OK\r\nContent-Length: 10\r\n\r\n" + `{"encodedJITConfig":"secret"}`},
		{"no length", "200 OK\r\nContent-Length: 0\r\n\r\n" + `{"encodedJITConfig":"secret"}`},
		{"no content", "204 No Content\r\n\r\n" + `{"encodedJITConfig":"secret"}`},
		{"after a valid answer", fmt.Sprintf("200 OK\r\nContent-Length: %d\r\n\r\n%ssecret", len(valid), valid)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs := &syncBuffer{}
			usual := log.Writer()
			log.SetOutput(logs)
			defer log.SetOutput(usual)
			logging.FilterStandardLogger()

			mux := newScaleSetMux()
			mux.HandleFunc("POST /tenant/_apis/runtime/runnerscalesets/1/generatejitconfig", func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = io.WriteString(conn, "HTTP/1.1 "+tt.answer)
				t.Cleanup(func() { _ = conn.Close() })
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			c, err := NewClient(testConfig(t, srv.URL), metrics.New(), logging.New("error"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.scaleSets.GenerateJitRunnerConfig(t.Context(), &scaleset.RunnerScaleSetJitRunnerSetting{}, 1); err != nil {
				wantNoSecret(t, err)
			}
			const message = "Unsolicited response received on idle HTTP channel"
			for end := time.Now().Add(10 * time.Second); !strings.Contains(logs.String(), message) && time.Now().Before(end); {
				time.Sleep(10 * time.Millisecond)
			}
			if got := logs.String(); !strings.HasSuffix(got, message+"\n") || strings.Contains(got, "secret") {
				t.Errorf("Expected the message without the data, got %q", got)
			}
		})
	}
}
