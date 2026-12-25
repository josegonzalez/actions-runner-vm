package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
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
	"ListJobs":         func(ctx context.Context, c *Client) error { _, err := c.ListJobs(ctx, time.Hour, ""); return err },
	"CreateToken":      func(ctx context.Context, c *Client) error { _, err := c.CreateToken(ctx, "", nil); return err },
	"ListTokens":       func(ctx context.Context, c *Client) error { _, err := c.ListTokens(ctx); return err },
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
