package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"time"
)

func createTokenAt(url string) error {
	_, err := New(url, "").CreateToken(context.Background(), "ci", []string{"read"}, 0)
	return err
}

// checkTokenError checks an error that has to say whether a token may exist.
func checkTokenError(t *testing.T, err error, mayExist bool) {
	t.Helper()
	if err == nil {
		t.Fatal("Expected an error")
	}
	if got := errors.Is(err, ErrTokenMayExist); got != mayExist {
		t.Errorf("Expected that a token may exist: %t, got %q", mayExist, err)
	}
	if got := strings.Contains(err.Error(), "a token may have been created"); got != mayExist {
		t.Errorf("Expected the hint: %t, got %q", mayExist, err)
	}
}

func TestCreateToken_FailedAnswer(t *testing.T) {
	for _, tt := range []struct {
		name     string
		status   int
		body     string
		mayExist bool
	}{
		{"no ID and no token", 201, `{}`, true},
		{"null", 201, `null`, true},
		{"no token", 201, `{"id":"t1"}`, true},
		{"no ID", 201, `{"token":"arvm_secret"}`, true},
		{"empty", 201, "", true},
		{"not JSON", 201, "<html>", true},
		{"another success", 200, `{"id":"t1","token":"arvm_secret"}`, true},
		{"redirect without an address", 302, "", false},
		{"bad request", 400, `{"error":"x"}`, false},
		{"no valid token", 401, `{"error":"x"}`, false},
		{"scope", 403, `{"error":"x"}`, false},
		{"refused without a reason", 403, "<html>", false},
		{"server error", 500, `{"error":"x"}`, false},
		{"server error without a reason", 500, "<html>", true},
		{"proxy without a server", 502, "<html>", true},
		{"proxy with a reason", 502, `{"error":"x"}`, true},
		{"proxy that lost the server", 503, "upstream connect error", true},
		{"proxy that lost the server, with a reason", 503, `{"error":"x"}`, true},
		{"proxy that stopped waiting", 504, "", true},
		{"proxy that stopped waiting, with a reason", 504, `{"error":"x"}`, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				io.WriteString(w, tt.body)
			}))
			defer server.Close()
			err := createTokenAt(server.URL)
			checkTokenError(t, err, tt.mayExist)
			if status := fmt.Sprintf("unexpected status: %d", tt.status); tt.status != 201 && !strings.Contains(err.Error(), status) {
				t.Errorf("Expected %q, got %q", status, err)
			}
			if strings.Contains(err.Error(), "arvm_secret") {
				t.Errorf("Expected no token in %q", err)
			}
		})
	}
}

// The cause of an error must stay available.
func TestCreateToken_BrokenAnswer(t *testing.T) {
	answerWith := func(text string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = io.WriteString(conn, text)
			_ = conn.Close()
		}
	}
	isURLError := func(err error) bool { _, ok := errors.AsType[*url.Error](err); return ok }
	for name, tt := range map[string]struct {
		handler http.HandlerFunc
		is      func(error) bool
	}{
		"cut off": {
			answerWith("HTTP/1.1 201 Created\r\nContent-Length: 100\r\n\r\n{\"id\":\"t1\",\"tok"),
			func(err error) bool { return errors.Is(err, io.ErrUnexpectedEOF) },
		},
		"cut off error": {
			answerWith("HTTP/1.1 500 Internal Server Error\r\nContent-Length: 100\r\n\r\n{\"error\":\"da"),
			func(err error) bool { return true },
		},
		"closed without an answer": {answerWith(""), func(err error) bool { return isURLError(err) && errors.Is(err, io.EOF) }},
		"cut off status":           {answerWith("HTTP/1.1 20"), isURLError},
		"invalid time": {
			answerWith("HTTP/1.1 201 Created\r\nConnection: close\r\n\r\n{\"id\":\"t1\",\"token\":\"arvm_secret\",\"expires_at\":\"soon\"}"),
			func(err error) bool { _, ok := errors.AsType[*time.ParseError](err); return ok },
		},
		"wrong type": {
			answerWith("HTTP/1.1 201 Created\r\nConnection: close\r\n\r\n{\"id\":1}"),
			func(err error) bool { _, ok := errors.AsType[*json.UnmarshalTypeError](err); return ok },
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(tt.handler)
			defer server.Close()
			err := createTokenAt(server.URL)
			checkTokenError(t, err, true)
			if !tt.is(err) {
				t.Errorf("Expected the cause to be kept, got %#v", err)
			}
		})
	}
}

func TestCreateToken_Timeout(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	defer server.Close()
	defer close(release)
	c := New(server.URL, "")
	c.httpClient.Timeout = 50 * time.Millisecond
	_, err := c.CreateToken(context.Background(), "ci", nil, 0)
	checkTokenError(t, err, true)
	if timeout, ok := errors.AsType[net.Error](err); !ok || !timeout.Timeout() {
		t.Errorf("Expected a timeout, got %v", err)
	}
}

func TestCreateToken_NeverReached(t *testing.T) {
	// Nothing listens on port 1. A server that starts later could get the port of a
	// closed one
	const closed = "http://127.0.0.1:1"
	redirect := httptest.NewServer(http.RedirectHandler(closed+"/api/v1/tokens", http.StatusTemporaryRedirect))
	defer redirect.Close()
	plain := httptest.NewServer(http.NotFoundHandler())
	defer plain.Close()

	t.Run("connection refused", func(t *testing.T) {
		err := createTokenAt(closed)
		checkTokenError(t, err, false)
		if !errors.Is(err, syscall.ECONNREFUSED) {
			t.Errorf("Expected the cause to be kept, got %v", err)
		}
	})
	t.Run("after a redirect", func(t *testing.T) { checkTokenError(t, createTokenAt(redirect.URL), false) })
	t.Run("no TLS", func(t *testing.T) {
		checkTokenError(t, createTokenAt(strings.Replace(plain.URL, "http:", "https:", 1)), false)
	})
	t.Run("proxy refuses the connection", func(t *testing.T) {
		c := New("https://arvm.example", "")
		c.httpClient.Transport = &http.Transport{Proxy: http.ProxyURL(refusingProxy(t, "Bad Gateway")), DisableKeepAlives: true}
		_, err := c.CreateToken(context.Background(), "ci", nil, 0)
		checkTokenError(t, err, false)
	})
	t.Run("canceled before", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := New(plain.URL, "").CreateToken(ctx, "ci", nil, 0)
		checkTokenError(t, err, false)
	})
}

// A redirect of this kind, such as to https, turns the request into one that
// only lists tokens.
func TestCreateToken_RedirectToList(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			http.Redirect(w, r, r.URL.Path, http.StatusMovedPermanently)
			return
		}
		io.WriteString(w, "[]")
	}))
	defer server.Close()
	checkTokenError(t, createTokenAt(server.URL), false)
}

// A server that redirects a request did not create a token.
func TestCreateToken_FailsAfterRedirect(t *testing.T) {
	for _, tt := range []struct {
		name     string
		status   int
		to       string
		mayExist bool
	}{
		{"list fails", 301, "/fails", false},
		{"list breaks off", 302, "/breaks", false},
		{"list after a 303", 303, "/breaks", false},
		{"invalid address", 307, "http://a b/", false},
		{"unknown scheme", 307, "other://arvm.example/", false},
		{"loop", 307, "/api/v1/tokens", false},
		{"list loop", 302, "/api/v1/tokens", false},
		// The request itself is sent again
		{"request fails", 307, "/fails", true},
		{"request breaks off", 308, "/breaks", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/fails":
					w.WriteHeader(http.StatusBadGateway)
				case "/breaks":
					panic(http.ErrAbortHandler)
				default:
					w.Header().Set("Location", tt.to)
					w.WriteHeader(tt.status)
				}
			}))
			defer server.Close()
			checkTokenError(t, createTokenAt(server.URL), tt.mayExist)
		})
	}
}

// Errors of decoding an answer can quote it.
func TestErrors_PrintableJSON(t *testing.T) {
	const badTime = `"created_at":"\u007f\u009b","updated_at":"\u007f","queued_at":"\u007f","expires_at":"\u007f"`
	for name, call := range map[string]func(ctx context.Context, c *Client) error{
		"[{" + badTime + "}] ListRunners": methods["ListRunners"],
		"{" + badTime + "} GetRunner":     methods["GetRunner"],
		"[{" + badTime + "}] ListJobs":    methods["ListJobs"],
		"[{" + badTime + "}] ListTokens":  methods["ListTokens"],
		"{" + badTime + "} CreateToken":   methods["CreateToken"],
	} {
		body, method, _ := strings.Cut(name, " ")
		t.Run(method, func(t *testing.T) {
			// As the characters themselves, which JSON allows
			body = strings.NewReplacer(`\u007f`, "\u007f", `\u009b`, "\u009b").Replace(body)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					w.WriteHeader(http.StatusCreated)
				}
				io.WriteString(w, body)
			}))
			defer server.Close()
			err := call(context.Background(), New(server.URL, ""))
			if err == nil || !strings.Contains(err.Error(), "parsing time") || printable(err.Error()) != err.Error() {
				t.Fatalf("Expected a printable error about the time, got %q", err)
			}
			if _, ok := errors.AsType[*time.ParseError](err); !ok {
				t.Errorf("Expected the cause to be kept, got %#v", err)
			}
		})
	}
}
