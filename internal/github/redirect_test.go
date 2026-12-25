package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/actions/scaleset"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
)

const (
	testAPI     = "https://api.github.com"
	testService = "https://service.example.com/tenant" // GitHub's address for scale sets
	testQueue   = "https://queue.example.com/messages" // Its message queue
	testSets    = testService + "/_apis/runtime/runnerscalesets"
)

// redirectedAPI answers the requests of a client without a network, at any
// address. It redirects the requests that start with from to another address.
type redirectedAPI struct {
	config string // github.api_url
	from   string // Method and address
	to     string

	mu    sync.Mutex
	asked []string // Method and address of each request
}

func (a *redirectedAPI) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}
	reply := func(status int, body string) (*http.Response, error) {
		return &http.Response{
			StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)),
			Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Header: http.Header{}, Request: r,
		}, nil
	}
	request := r.Method + " " + r.URL.Scheme + "://" + r.URL.Host + r.URL.Path
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked = append(a.asked, request)
	if a.from == request {
		resp, err := reply(http.StatusTemporaryRedirect, "")
		resp.Header.Set("Location", a.to)
		return resp, err
	}

	// By the end of the path, so that it works after a redirect too
	path := r.URL.Path
	switch {
	case strings.HasSuffix(path, "/access_tokens"), strings.HasSuffix(path, "/registration-token"):
		return reply(201, `{"token":"t","expires_at":"2100-01-01T00:00:00Z"}`)
	case strings.HasSuffix(path, "/runner-registration"):
		w := httptest.NewRecorder()
		newScaleSetMux().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v3/actions/runner-registration", nil))
		var connection map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &connection); err != nil {
			return nil, err
		}
		return reply(200, fmt.Sprintf(`{"url":%q,"token":%q}`, testService, connection["token"]))
	case strings.HasSuffix(path, "/sessions"):
		return reply(200, fmt.Sprintf(`{"sessionId":"6c1f2e9d-7b34-4f0b-8a57-5b0e3c1a92d4","messageQueueUrl":%q,"messageQueueAccessToken":"q","statistics":{}}`, testQueue))
	case strings.Contains(path, "/messages") && r.Method == http.MethodGet:
		return reply(200, `{"messageId":7,"messageType":"RunnerScaleSetJobMessages"}`)
	case strings.Contains(path, "/messages"), strings.Contains(path, "/sessions/"):
		return reply(204, "")
	case strings.HasSuffix(path, "/acquirejobs"):
		return reply(200, `{"count":1,"value":[5]}`)
	case strings.HasSuffix(path, "/generatejitconfig"):
		return reply(200, `{"runner":{"id":42},"encodedJITConfig":"x"}`)
	}
	return reply(404, "")
}

// client returns a client that sends its requests to a.
func (a *redirectedAPI) client(t *testing.T) *Client {
	t.Helper()
	cfg := testOrg
	cfg.AppID, cfg.InstallationID, cfg.PrivateKey, cfg.APIURL = 1, 2, testPrivateKey(t), a.config
	c, err := newClient(cfg, &http.Client{Transport: a}, &http.Client{Transport: a}, metrics.New(), logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// useScaleSet sends each kind of request that the listener sends.
func useScaleSet(ctx context.Context, c *Client) error {
	api := scaleSetClient{c.scaleSets}
	s, err := api.OpenSession(ctx, 1, "owner")
	if err != nil {
		return err
	}
	message, err := s.GetMessage(ctx, 0, 1)
	if err != nil {
		return err
	}
	if message == nil || message.MessageID != 7 {
		return fmt.Errorf("unexpected message: %+v", message)
	}
	if err := s.DeleteMessage(ctx, message.MessageID); err != nil {
		return err
	}
	if _, err := s.AcquireJobs(ctx, []int64{5}); err != nil {
		return err
	}
	if _, err := api.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{}, 1); err != nil {
		return err
	}
	return s.Close(ctx)
}

// GitHub gives the addresses of the service and the queue in its answers. They
// are on other hosts than the API, and are no redirects.
func TestScaleSetAddresses(t *testing.T) {
	a := &redirectedAPI{}
	if err := useScaleSet(t.Context(), a.client(t)); err != nil {
		t.Fatal(err)
	}
	asked := strings.Join(a.asked, "\n")
	for _, want := range []string{"POST " + testAPI + "/", "POST " + testSets + "/1/sessions", "GET " + testQueue, "DELETE " + testQueue + "/7"} {
		if !strings.Contains(asked, want) {
			t.Errorf("Expected %s, got\n%s", want, asked)
		}
	}
}

func TestScaleSetRedirects(t *testing.T) {
	for _, request := range []struct{ name, method, address string }{
		{"installation token", "POST", testAPI + "/app/installations/2/access_tokens"},
		{"registration token", "POST", testAPI + "/orgs/o/actions/runners/registration-token"},
		{"registration", "POST", testAPI + "/actions/runner-registration"},
		{"session", "POST", testSets + "/1/sessions"},
		{"messages", "GET", testQueue},
		{"delete message", "DELETE", testQueue + "/7"},
		{"acquire jobs", "POST", testSets + "/1/acquirejobs"},
		{"runner", "POST", testSets + "/1/generatejitconfig"},
		{"close session", "DELETE", testSets + "/1/sessions/6c1f2e9d-7b34-4f0b-8a57-5b0e3c1a92d4"},
	} {
		rest := strings.TrimPrefix(request.address, "https://")
		host, path, _ := strings.Cut(rest, "/")
		for _, tt := range []struct {
			name, to string
			follow   bool
		}{
			{"same server", "https://" + host + "/moved/" + path, true},
			{"same server with its port", "https://" + host + ":443/moved/" + path, true},
			{"another host", "https://other.example.org/" + path, false},
			{"subdomain", "https://x." + host + "/" + path, false},
			{"another port", "https://" + host + ":8443/" + path, false},
			{"http", "http://" + host + "/" + path, false},
			{"http on the same port", "http://" + host + ":443/" + path, false},
		} {
			t.Run(request.name+" "+tt.name, func(t *testing.T) {
				a := &redirectedAPI{from: request.method + " " + request.address, to: tt.to}
				err := useScaleSet(t.Context(), a.client(t))
				redirected, reached := 0, 0
				for _, asked := range a.asked {
					if asked == a.from {
						redirected++
					}
					if asked == request.method+" "+tt.to {
						reached++
					}
				}
				if tt.follow {
					if err != nil || redirected == 0 || reached != redirected {
						t.Errorf("Expected the redirect to be followed, got %v and\n%s", err, strings.Join(a.asked, "\n"))
					}
					return
				}
				if !errors.Is(err, errRefusedRedirect) || reached != 0 {
					t.Errorf("Expected an error and no request to %s, got %v and\n%s", tt.to, err, strings.Join(a.asked, "\n"))
				}
				if redirected != 1 {
					t.Errorf("Expected no other attempt, got %d", redirected)
				}
			})
		}
	}
}

func TestScaleSetRedirects_ToHTTPS(t *testing.T) {
	const path = "/api/v3/actions/runner-registration"
	for _, tt := range []struct {
		name, server, to string
		follow           bool
	}{
		{"default port", "http://github.example.com", "https://github.example.com", true},
		{"from another port", "http://github.example.com:8080", "https://github.example.com", true},
		{"configured port", "http://github.example.com:8080", "https://github.example.com:8080", true},
		{"another port", "http://github.example.com", "https://github.example.com:8443", false},
		{"another host", "http://github.example.com", "https://other.example.com", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := &redirectedAPI{config: tt.server + "/api/v3", from: "POST " + tt.server + path, to: tt.to + path}
			err := useScaleSet(t.Context(), a.client(t))
			reached := strings.Contains(strings.Join(a.asked, "\n"), "POST "+tt.to+path)
			if tt.follow != (err == nil) || tt.follow != reached || !tt.follow && !errors.Is(err, errRefusedRedirect) {
				t.Errorf("Expected the redirect to be followed: %t, got %v and\n%s", tt.follow, err, strings.Join(a.asked, "\n"))
			}
		})
	}
}

// The REST client does not follow redirects of the request for its token at all.
func TestRedirects_InstallationToken(t *testing.T) {
	a := &redirectedAPI{from: "POST " + testAPI + "/app/installations/2/access_tokens", to: "https://x.api.github.com/access_tokens"}
	if _, err := a.client(t).GetRunner(t.Context(), 42); err == nil || len(a.asked) != 1 {
		t.Errorf("Expected an error after one request, got %v and %v", err, a.asked)
	}
}

// These letters count as s and k without regard to case, but the hosts differ.
func TestRedirects_OtherLetters(t *testing.T) {
	const path = "/api/v3/actions/runner-registration"
	for _, tt := range []struct {
		name, server, to string
		follow           bool
	}{
		{"other case", "https://sk.example.com", "https://SK.example.com", true},
		{"U+017F", "https://sk.example.com", "https://\u017fk.example.com", false},
		{"U+212A", "https://sk.example.com", "https://s\u212a.example.com", false},
		{"U+017F, escaped", "https://sk.example.com", "https://%C5%BFk.example.com", false},
		{"U+212A, escaped", "https://sk.example.com", "https://s%E2%84%AA.example.com", false},
		{"other host with such letters", "https://sk.example.com", "https://\u00fc.example.com", false},
		{"same host with such letters", "https://\u00fc.example.com", "https://\u00fc.example.com", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var asked []string
			usual := &redirectedAPI{}
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				redirected := r.URL.Path == path || r.URL.Path == "/api/v3/orgs/o/actions/runners/42"
				if redirected || strings.HasPrefix(r.URL.Path, "/moved") {
					asked = append(asked, r.URL.Host)
				}
				if redirected {
					return &http.Response{StatusCode: 307, Body: http.NoBody, Header: http.Header{"Location": {tt.to + "/moved" + r.URL.Path}}, Request: r}, nil
				}
				if strings.HasSuffix(r.URL.Path, "/42") {
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":42}`)), Header: http.Header{}, Request: r}, nil
				}
				return usual.RoundTrip(r)
			})
			cfg := testOrg
			cfg.AppID, cfg.InstallationID, cfg.PrivateKey, cfg.APIURL = 1, 2, testPrivateKey(t), tt.server+"/api/v3"
			c, err := newClient(cfg, &http.Client{Transport: transport}, &http.Client{Transport: transport}, metrics.New(), logging.New("error"))
			if err != nil {
				t.Fatal(err)
			}
			for name, call := range map[string]func() error{
				"REST":       func() error { _, err := c.GetRunner(t.Context(), 42); return err },
				"scale sets": func() error { return useScaleSet(t.Context(), c) },
			} {
				asked = nil
				err := call()
				if tt.follow && (err != nil || len(asked) != 2) || !tt.follow && (!errors.Is(err, errRefusedRedirect) || len(asked) != 1) {
					t.Errorf("%s: expected the redirect to be followed: %t, got %v and %q", name, tt.follow, err, asked)
				}
			}
		})
	}
}

// The address of a redirect can have a signature or a password.
func TestRedirects_ErrorWithoutSecrets(t *testing.T) {
	for _, tt := range []struct{ name, to, want string }{
		{"another server", "https://user:secret@other.example.org/secret?sig=secret#secret", `another server: \"https://other.example.org\"`},
		{"only a user", "https://secret@other.example.org:8443/", `another server: \"https://other.example.org:8443\"`},
		{"invalid", "https://secret@other example/?sig=secret", "refused a redirect to an invalid address"},
		{"password on the same server", "https://user:secret@HOST/moved?sig=secret#secret", `an address with a user or password: \"https://HOST\"`},
		{"user on the same server", "https://secret@HOST/moved", `an address with a user or password: \"https://HOST\"`},
		{"control characters", "https://other.example.org%1B[2J/?sig=secret", "refused a redirect"},
		{"other scheme", "secret:secret?secret", "refused a redirect"},
	} {
		for _, api := range []string{"REST", "scale sets"} {
			t.Run(tt.name+" "+api, func(t *testing.T) {
				from, host := "GET "+testAPI+"/orgs/o/actions/runners/42", "api.github.com"
				if api == "scale sets" {
					from, host = "GET "+testQueue, "queue.example.com"
				}
				a := &redirectedAPI{from: from, to: strings.ReplaceAll(tt.to, "HOST", host)}
				c := a.client(t)
				var err error
				if api == "REST" {
					_, err = c.GetRunner(t.Context(), 42)
				} else {
					err = useScaleSet(t.Context(), c)
				}
				if !errors.Is(err, errRefusedRedirect) {
					t.Fatalf("Expected a refused redirect, got %v", err)
				}
				text := err.Error()
				if strings.Contains(strings.Join(a.asked, "\n"), "/moved") {
					t.Error("Expected no request to the new address")
				}
				if want := strings.NewReplacer(`\"`, `"`, "HOST", host).Replace(tt.want); !strings.Contains(text, want) {
					t.Errorf("Expected %q, got %s", want, text)
				}
				if tt.name != "other scheme" && strings.Contains(text, "secret") || strings.Contains(text, "\x1b") {
					t.Errorf("Expected no part of the address besides the server, got %s", text)
				}
			})
		}
	}
}

// closedBody records whether it was closed.
type closedBody struct {
	io.Reader
	closed bool
}

func (b *closedBody) Close() error {
	b.closed = true
	return nil
}

func TestRedirects_EveryStatus(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		for name, call := range map[string]func(c *Client) error{
			"REST":       func(c *Client) error { _, err := c.GetRunner(t.Context(), 42); return err },
			"scale sets": func(c *Client) error { return useScaleSet(t.Context(), c) },
		} {
			t.Run(fmt.Sprintf("%s, status %d", name, status), func(t *testing.T) {
				body, requests := &closedBody{Reader: strings.NewReader("text")}, 0
				c := (&redirectedAPI{}).clientWith(t, func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "other.example.org" {
						t.Error("Expected no request to the other server")
					}
					if !strings.HasSuffix(r.URL.Path, "/runners/42") && !strings.HasSuffix(r.URL.Path, "/messages") {
						return nil, nil
					}
					requests++
					resp := textAnswer(r, status, "")
					resp.Header.Set("Location", "https://other.example.org/")
					resp.Body = body
					return resp, nil
				})
				if err := call(c); !errors.Is(err, errRefusedRedirect) || requests != 1 {
					t.Errorf("Expected a refused redirect after one request, got %v after %d", err, requests)
				}
				if !body.closed {
					t.Error("Expected the body of the answer to be closed")
				}
			})
		}
	}
}

func TestRedirects_Loop(t *testing.T) {
	a := &redirectedAPI{from: "GET " + testAPI + "/orgs/o/actions/runners/42", to: "/orgs/o/actions/runners/42"}
	if _, err := a.client(t).GetRunner(t.Context(), 42); err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
		t.Errorf("Expected an error after 10 redirects, got %v", err)
	}
}

func TestInstallationToken_LargeAnswer(t *testing.T) {
	for name, call := range map[string]func(c *Client) error{
		"REST":       func(c *Client) error { _, err := c.GetRunner(context.Background(), 42); return err },
		"scale sets": func(c *Client) error { return useScaleSet(context.Background(), c) },
	} {
		t.Run(name, func(t *testing.T) {
			body, requests := &endless{start: strings.NewReader(`{"token":"`)}, 0
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				if body.read > 2*maxRESTAnswer {
					return nil, errors.New("read too much")
				}
				// Has an end, so that the test ends without a limit too
				return &http.Response{StatusCode: 201, Body: io.NopCloser(io.LimitReader(body, 3*maxRESTAnswer)), ContentLength: -1, Header: http.Header{}, Request: r}, nil
			})
			cfg := testOrg
			cfg.AppID, cfg.InstallationID, cfg.PrivateKey = 1, 2, testPrivateKey(t)
			c, err := newClient(cfg, &http.Client{Transport: transport}, &http.Client{Transport: transport}, metrics.New(), logging.New("error"))
			if err != nil {
				t.Fatal(err)
			}
			if err := call(c); err == nil || requests != 1 {
				t.Errorf("Expected an error after one request, got %v after %d", err, requests)
			}
			if body.read > maxRESTAnswer {
				t.Errorf("Expected at most %d bytes to be read, got %d", maxRESTAnswer, body.read)
			}
		})
	}
}

// Every answer with a token has the limit, also after a redirect to a path that
// does not say so.
func TestScaleSetTokens_LargeAnswer(t *testing.T) {
	for _, path := range []string{
		"/app/installations/2/access_tokens", "/orgs/o/actions/runners/registration-token", "/actions/runner-registration",
	} {
		for _, redirects := range []int{0, 1, 2} {
			t.Run(fmt.Sprintf("%s after %d redirects", path, redirects), func(t *testing.T) {
				usual, body, moved := &redirectedAPI{}, &endless{start: strings.NewReader(`{"token":"`)}, 0
				transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path != path && r.URL.Path != "/moved" {
						return usual.RoundTrip(r)
					}
					if moved < redirects {
						moved++
						return &http.Response{StatusCode: 307, Body: http.NoBody, Header: http.Header{"Location": {"/moved"}}, Request: r}, nil
					}
					status := 201
					if strings.HasSuffix(path, "/runner-registration") {
						status = 200
					}
					return &http.Response{StatusCode: status, Body: io.NopCloser(io.LimitReader(body, 3*maxRESTAnswer)), ContentLength: -1, Header: http.Header{}, Request: r}, nil
				})
				cfg := testOrg
				cfg.AppID, cfg.InstallationID, cfg.PrivateKey = 1, 2, testPrivateKey(t)
				c, err := newClient(cfg, &http.Client{Transport: transport}, &http.Client{Transport: transport}, metrics.New(), logging.New("error"))
				if err != nil {
					t.Fatal(err)
				}
				if err := useScaleSet(t.Context(), c); err == nil || body.read == 0 || body.read > maxRESTAnswer {
					t.Errorf("Expected an error after at most %d bytes, got %v after %d", maxRESTAnswer, err, body.read)
				}
			})
		}
	}
}

// Messages and JIT configurations can be larger than answers of the REST API.
func TestScaleSet_LargeAnswers(t *testing.T) {
	large := strings.Repeat("x", 2*maxRESTAnswer)
	usual := &redirectedAPI{}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := usual.RoundTrip(r)
		if err != nil {
			return nil, err
		}
		body := ""
		switch {
		case strings.HasSuffix(r.URL.Path, "/generatejitconfig"):
			body = `{"runner":{"id":42},"encodedJITConfig":"` + large + `"}`
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/messages"):
			jobs, err := json.Marshal([]map[string]string{{"messageType": "JobAvailable", "jobDisplayName": large}})
			if err != nil {
				return nil, err
			}
			message, err := json.Marshal(map[string]any{"messageId": 7, "messageType": "RunnerScaleSetJobMessages", "body": string(jobs)})
			if err != nil {
				return nil, err
			}
			body = string(message)
		default:
			return resp, nil
		}
		resp.Body, resp.ContentLength = io.NopCloser(strings.NewReader(body)), int64(len(body))
		return resp, nil
	})
	cfg := testOrg
	cfg.AppID, cfg.InstallationID, cfg.PrivateKey = 1, 2, testPrivateKey(t)
	c, err := newClient(cfg, &http.Client{Transport: transport}, &http.Client{Transport: transport}, metrics.New(), logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	api := scaleSetClient{c.scaleSets}
	s, err := api.OpenSession(t.Context(), 1, "owner")
	if err != nil {
		t.Fatal(err)
	}
	message, err := s.GetMessage(t.Context(), 0, 1)
	if err != nil || len(message.JobAvailableMessages) != 1 || message.JobAvailableMessages[0].JobDisplayName != large {
		t.Errorf("Expected the whole message, got %v", err)
	}
	jit, err := api.GenerateJitRunnerConfig(t.Context(), &scaleset.RunnerScaleSetJitRunnerSetting{}, 1)
	if err != nil || jit.EncodedJITConfig != large {
		t.Errorf("Expected the whole configuration, got %v", err)
	}
}
