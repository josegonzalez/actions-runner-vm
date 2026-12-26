package notify

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const secret = "/services/T000/XXXX"

func TestSend(t *testing.T) {
	var got *http.Request
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		got, body = r, string(data)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	if err := Send(t.Context(), srv.URL+secret, "arvm on a:\n- \"b\" &amp; c"); err != nil {
		t.Fatal(err)
	}
	if got.Method != http.MethodPost || got.URL.Path != secret || got.Header.Get("Content-Type") != "application/json" || !strings.HasPrefix(got.Header.Get("User-Agent"), "arvm/") {
		t.Errorf("Unexpected request %+v", got)
	}
	if want := `{"text":"arvm on a:\n- \"b\" \u0026amp; c"}`; body != want {
		t.Errorf("Expected the body %s, got %s", want, body)
	}
}

// Neither the address nor its host is in an error.
func TestSend_Errors(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("Expected no request to the other address")
	}))
	defer other.Close()
	answer := func(status int) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", other.URL+secret)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, "XXXX")
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	closed := httptest.NewServer(nil)
	closed.Close()
	encrypted := httptest.NewTLSServer(nil)
	defer encrypted.Close()
	garbage, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = garbage.Close() }()
	go func() {
		for {
			c, err := garbage.Accept()
			if err != nil {
				return
			}
			_, _ = io.WriteString(c, "XXXX XXXX XXXX\r\n\r\n")
			_ = c.Close()
		}
	}()

	for _, tt := range []struct{ name, address, want string }{
		{"not found", answer(404), "the answer had status 404"},
		{"error", answer(500), "the answer had status 500"},
		{"redirect", answer(302), "the answer was a redirect (status 302), which arvm does not follow"},
		{"redirect with the body", answer(307), "the answer was a redirect (status 307), which arvm does not follow"},
		{"closed port", closed.URL, "the host refused the connection"},
		{"certificate", encrypted.URL, "the certificate of the host is not valid"},
		{"no HTTPS", strings.Replace(answer(200), "http:", "https:", 1), "the host does not answer with HTTPS"},
		{"no HTTP", "http://" + garbage.Addr().String(), "the connection failed"},
		{"unknown host", "http://secret-host.invalid", "the name of the host could not be looked up"},
		{"address", "http://secret-host:port", "the address is not valid"},
	} {
		err := Send(t.Context(), tt.address+secret, "text")
		if err == nil || err.Error() != tt.want {
			t.Errorf("%s: expected %q, got %v", tt.name, tt.want, err)
		}
	}
}

// No connection stays open, and an answer cannot use much memory.
func TestSend_Connection(t *testing.T) {
	for size, want := range map[int]string{1 << 10: "", 200 << 10: "the connection failed"} {
		closes := make(chan bool, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			closes <- r.Close
			w.Header().Set("X-Long", strings.Repeat("x", size))
		}))
		err := Send(t.Context(), srv.URL, "text")
		if got := fmt.Sprint(err); want == "" && err != nil || want != "" && got != want {
			t.Errorf("Expected %q for a header of %d bytes, got %v", want, size, err)
		}
		if !<-closes {
			t.Error("Expected a request that closes the connection")
		}
		srv.Close()
	}
}

func TestSend_Proxy(t *testing.T) {
	refused := &net.OpError{Op: "proxyconnect", Net: "tcp", Err: errors.New("dial tcp XXXX")}
	if got := kindOf(refused, sendLimit); got != "the connection to the proxy failed" {
		t.Errorf("Unexpected error %q", got)
	}
}

// A server that takes the request but never answers.
func TestSend_NoAnswer(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, cancel)
	if err := Send(ctx, srv.URL, "text"); !errors.Is(err, context.Canceled) {
		t.Errorf("Expected the request to end with the context, got %v", err)
	}
	if err := post(t.Context(), srv.URL+secret, "text", 200*time.Millisecond); err == nil || err.Error() != "there was no answer within 200ms" {
		t.Errorf("Expected an error about the time, got %v", err)
	}
}
