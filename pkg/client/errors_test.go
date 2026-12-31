package client

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// methods calls each method of the client that sends a request.
var methods = map[string]func(ctx context.Context, c *Client) error{
	"ListRunners":      func(ctx context.Context, c *Client) error { _, err := c.ListRunners(ctx, "", ""); return err },
	"GetRunner":        func(ctx context.Context, c *Client) error { _, err := c.GetRunner(ctx, "r1"); return err },
	"GetRunnerLogs":    func(ctx context.Context, c *Client) error { _, err := c.GetRunnerLogs(ctx, "r1"); return err },
	"FollowRunnerLogs": func(ctx context.Context, c *Client) error { return c.FollowRunnerLogs(ctx, "r1", io.Discard) },
	"DeleteRunner":     func(ctx context.Context, c *Client) error { return c.DeleteRunner(ctx, "r1") },
	"ListPools":        func(ctx context.Context, c *Client) error { _, err := c.ListPools(ctx); return err },
	"GetPoolStatus":    func(ctx context.Context, c *Client) error { _, err := c.GetPoolStatus(ctx, "linux"); return err },
	"EnablePool":       func(ctx context.Context, c *Client) error { return c.EnablePool(ctx, "linux") },
	"DisablePool":      func(ctx context.Context, c *Client) error { return c.DisablePool(ctx, "linux") },
	"GetPause":         func(ctx context.Context, c *Client) error { _, err := c.GetPause(ctx); return err },
	"Pause":            func(ctx context.Context, c *Client) error { return c.Pause(ctx) },
	"Resume":           func(ctx context.Context, c *Client) error { return c.Resume(ctx) },
	"ListJobs":         func(ctx context.Context, c *Client) error { _, err := c.ListJobs(ctx, time.Hour, ""); return err },
	"GetUsage":         func(ctx context.Context, c *Client) error { _, err := c.GetUsage(ctx, time.Hour, ""); return err },
	"CreateToken":      func(ctx context.Context, c *Client) error { _, err := c.CreateToken(ctx, "", nil, 0); return err },
	"ListTokens":       func(ctx context.Context, c *Client) error { _, err := c.ListTokens(ctx); return err },
	"Ready":            func(ctx context.Context, c *Client) error { _, err := c.Ready(ctx); return err },
	"RevokeToken":      func(ctx context.Context, c *Client) error { return c.RevokeToken(ctx, "t1") },
}

func TestErrors_EveryMethod(t *testing.T) {
	client := reflect.TypeFor[*Client]()
	for i := range client.NumMethod() {
		if name := client.Method(i).Name; methods[name] == nil {
			t.Errorf("Expected %s to be tested", name)
		}
	}

	for _, tt := range []struct {
		status     int
		body, want string
	}{
		{http.StatusForbidden, `{"error":"x"}`, "unexpected status: 403 Forbidden: x"},
		{http.StatusForbidden, "not JSON", "unexpected status: 403 Forbidden"},
		{http.StatusForbidden, "", "unexpected status: 403 Forbidden"},
		{http.StatusAccepted, `{"error":"x"}`, "unexpected status: 202 Accepted: x"},
		{http.StatusAccepted, "", "unexpected status: 202 Accepted"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tt.status)
			io.WriteString(w, tt.body)
		}))
		for name, call := range methods {
			want := tt.want
			if name == "DeleteRunner" && tt.status == http.StatusAccepted {
				want = ErrDeleting.Error()
			}
			if name == "CreateToken" && tt.status == http.StatusAccepted {
				want += ": " + ErrTokenMayExist.Error()
			}
			if err := call(context.Background(), New(server.URL, "")); err == nil || err.Error() != want {
				t.Errorf("%s, %d, %q: expected %q, got %v", name, tt.status, tt.body, want, err)
			}
		}
		server.Close()
	}
}

// The server can be another program, whose text must not control the terminal.
func TestStatusError(t *testing.T) {
	for name, tt := range map[string]struct{ status, body, want string }{
		"no message":         {"403 Forbidden", `{}`, "403 Forbidden"},
		"empty message":      {"403 Forbidden", `{"error":" \n"}`, "403 Forbidden"},
		"message not text":   {"403 Forbidden", `{"error":{"code":1}}`, "403 Forbidden"},
		"other letters":      {"403 Forbidden", `{"error":"não é 許可 <b>"}`, "403 Forbidden: não é 許可 <b>"},
		"lines":              {"403 Forbidden", `{"error":"one\r\n\ttwo\u2028three"}`, "403 Forbidden: one two three"},
		"terminal control":   {"403 Forbidden", `{"error":"a\u001b[2Jb\u009bc\u0007d\u007fe\u0000"}`, "403 Forbidden: a\uFFFD[2Jb\uFFFDc\uFFFDd\uFFFDe\uFFFD"},
		"writing direction":  {"403 Forbidden", `{"error":"a\u202eb\u200bc"}`, "403 Forbidden: a\uFFFDb\uFFFDc"},
		"invalid UTF-8":      {"403 Forbidden", "{\"error\":\"a\x9bb\"}", "403 Forbidden: a\uFFFDb"},
		"control in status":  {"403 \x1b[2J\x9b", `{"error":"x"}`, "403 \uFFFD[2J\uFFFD: x"},
		"longest message":    {"403 Forbidden", `{"error":"` + strings.Repeat("a", maxErrorBytes-12) + `"}`, "403 Forbidden: " + strings.Repeat("a", maxErrorBytes-12)},
		"message too long":   {"403 Forbidden", `{"error":"` + strings.Repeat("a", maxErrorBytes-11) + `"}`, "403 Forbidden"},
		"text after message": {"403 Forbidden", `{"error":"x"} more`, "403 Forbidden: x"},
	} {
		err := statusError(&http.Response{Status: tt.status, Body: io.NopCloser(strings.NewReader(tt.body))})
		if want := "unexpected status: " + tt.want; err.Error() != want {
			t.Errorf("%s: expected %.200q, got %.200q", name, want, err)
		}
	}
}

// endless is a body without an end that counts what is read.
type endless struct{ read int }

func (e *endless) Read(p []byte) (int, error) {
	if e.read > 1<<20 {
		return 0, errors.New("read too much")
	}
	for i := range p {
		p[i] = ' '
	}
	e.read += len(p)
	return len(p), nil
}

func TestStatusError_EndlessBody(t *testing.T) {
	body := &endless{}
	err := statusError(&http.Response{Status: "403 Forbidden", Body: io.NopCloser(body)})
	if err.Error() != "unexpected status: 403 Forbidden" || body.read > maxErrorBytes {
		t.Errorf("Expected only the status after at most %d bytes, got %q after %d", maxErrorBytes, err, body.read)
	}
}

// Following logs has no timeout, but reading an error that does not end has.
func TestErrors_SlowBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"error":"`)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}))
		for name, call := range methods {
			c := New("http://localhost", "")
			timeout := c.httpClient.Timeout
			c.httpClient = server.Client()
			c.httpClient.Timeout = timeout

			ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
			start := time.Now()
			err := call(ctx, c)
			cancel()
			if err == nil || err.Error() != "unexpected status: 403 Forbidden" || time.Since(start) != timeout {
				t.Errorf("%s: expected only the status after %s, got %v after %s", name, timeout, err, time.Since(start))
			}
		}
	})
}

// roundTripper answers requests without a network.
type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// brokenBody fails after it was read.
type brokenBody struct{ err error }

func (b brokenBody) Read([]byte) (int, error) { return 0, b.err }
func (b brokenBody) Close() error             { return nil }

// refusingProxy answers every request with a status text.
func refusingProxy(t *testing.T, text string) *url.URL {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_, _ = http.ReadRequest(bufio.NewReader(conn))
			_, _ = io.WriteString(conn, "HTTP/1.1 502 "+text+"\r\n\r\n")
			_ = conn.Close()
		}
	}()
	return &url.URL{Scheme: "http", Host: listener.Addr().String()}
}

// Errors of requests can have text of a server or a proxy too.
func TestErrors_Printable(t *testing.T) {
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://a%C2%9B2Jb.invalid/")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	// Fails like a lookup of the host that the server chose, without a network
	noHost := func(ctx context.Context, network, address string) (net.Conn, error) {
		if address == redirect.Listener.Addr().String() {
			return new(net.Dialer).DialContext(ctx, network, address)
		}
		host, _, _ := net.SplitHostPort(address)
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	isURLError := func(err error) bool { _, ok := errors.AsType[*url.Error](err); return ok }

	for name, tt := range map[string]struct {
		url       string
		transport http.RoundTripper
		want      string
		is        func(error) bool
	}{
		"proxy": {
			"https://arvm.example",
			&http.Transport{Proxy: http.ProxyURL(refusingProxy(t, "a\x1b[2Jb\u009bc")), DisableKeepAlives: true},
			"a\uFFFD[2Jb\uFFFDc", isURLError,
		},
		"redirect": {
			redirect.URL,
			&http.Transport{DialContext: noHost, DisableKeepAlives: true},
			"a\uFFFD2Jb.invalid",
			func(err error) bool { _, ok := errors.AsType[*net.DNSError](err); return ok && isURLError(err) },
		},
		"answer breaks off": {
			"http://arvm.example",
			roundTripper(func(r *http.Request) (*http.Response, error) {
				status := http.StatusOK
				if r.URL.Path == "/api/v1/tokens" && r.Method == http.MethodPost {
					status = http.StatusCreated
				}
				err := fmt.Errorf("a\x1b[2Jb\u009bc: %w", io.ErrUnexpectedEOF)
				return &http.Response{StatusCode: status, Body: brokenBody{err}, Request: r}, nil
			}),
			"a\uFFFD[2Jb\uFFFDc: unexpected EOF",
			func(err error) bool { return errors.Is(err, io.ErrUnexpectedEOF) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			for method, call := range methods {
				c := New(tt.url, "")
				c.httpClient.Transport = tt.transport
				err := call(context.Background(), c)
				if name == "answer breaks off" && slices.Contains([]string{"DeleteRunner", "EnablePool", "DisablePool", "Pause", "Resume", "Ready", "RevokeToken"}, method) {
					if err != nil {
						t.Errorf("%s: expected the answer not to be read, got %q", method, err)
					}
					continue
				}
				if err == nil || !strings.Contains(err.Error(), tt.want) || printable(err.Error()) != err.Error() {
					t.Errorf("%s: expected a printable error with %q, got %q", method, tt.want, err)
				} else if !tt.is(err) {
					t.Errorf("%s: expected the cause to be kept, got %#v", method, err)
				}
			}
		})
	}
}

func TestErrors_KeepTheirCause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// The server only notices that the client left once it has read this
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		}))
		for name, call := range methods {
			c := New("http://localhost", "")
			c.httpClient = server.Client()
			c.httpClient.Timeout = 30 * time.Second

			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(time.Second, cancel)
			if err := call(ctx, c); !errors.Is(err, context.Canceled) {
				t.Errorf("%s: expected the context's error, got %v", name, err)
			}

			err := call(context.Background(), c)
			if name == "FollowRunnerLogs" { // It has its own timer
				if err == nil || !strings.Contains(err.Error(), "timeout waiting for the server") {
					t.Errorf("%s: expected a timeout, got %v", name, err)
				}
				continue
			}
			if timeout, ok := errors.AsType[net.Error](err); !ok || !timeout.Timeout() || !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s: expected a timeout, got %v", name, err)
			}
		}
	})
}

// A broken server can send without end.
func TestAnswer_TooLarge(t *testing.T) {
	const limit = 1 << 20
	for size, want := range map[int]string{
		limit:      "",
		limit + 1:  "the answer of the server is too large: more than 1 MiB",
		64 * limit: "the answer of the server is too large: more than 1 MiB",
	} {
		for _, name := range []string{"ListRunners", "GetRunnerLogs"} {
			var sent atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// The list ends at the last byte
				for rest := size - 2; rest > 0; {
					n, err := w.Write(bytes.Repeat([]byte(" "), min(rest, 32<<10)))
					if err != nil {
						return
					}
					sent.Add(int64(n))
					rest -= n
				}
				_, _ = io.WriteString(w, "[]")
			}))
			c := New(server.URL, "")
			c.maxAnswer = limit
			err := methods[name](t.Context(), c)
			if got := fmt.Sprint(err); err == nil && want != "" || err != nil && got != want {
				t.Errorf("%s of %d bytes: expected error %q, got %v", name, size, want, err)
			}
			if errors.Is(err, ErrAnswerTooLarge) != (want != "") {
				t.Errorf("%s of %d bytes: unexpected kind of error %v", name, size, err)
			}
			server.Close()
			if size > 32*limit && sent.Load() > 32*limit {
				t.Errorf("%s: expected that the client stops reading", name)
			}
		}
	}
}
