package github

import (
	"context"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
)

// tcpProxy passes on connections to a server. It can stop passing on data without
// closing them, like a network that forgot about them.
type tcpProxy struct {
	net.Listener
	server      string
	accepted    atomic.Int32
	sent        atomic.Int32 // Pieces of data from clients
	received    atomic.Int32 // Pieces of data from the server
	mu          sync.Mutex
	connections []*proxyConnection
}

type proxyConnection struct {
	client, server net.Conn
	frozen         atomic.Bool
}

func newTCPProxy(t *testing.T, server string) *tcpProxy {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &tcpProxy{Listener: l, server: server}
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			client, err := l.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", p.server)
			if err != nil {
				_ = client.Close()
				continue
			}
			c := &proxyConnection{client: client, server: server}
			p.mu.Lock()
			p.connections = append(p.connections, c)
			p.mu.Unlock()
			p.accepted.Add(1)
			wg.Go(func() { c.pass(server, client, &p.sent) })
			wg.Go(func() { c.pass(client, server, &p.received) })
		}
	})
	t.Cleanup(func() {
		_ = l.Close()
		p.mu.Lock()
		for _, c := range p.connections {
			_ = c.client.Close()
			_ = c.server.Close()
		}
		p.mu.Unlock()
		wg.Wait()
	})
	return p
}

func (c *proxyConnection) pass(to, from net.Conn, pieces *atomic.Int32) {
	defer func() { _ = to.Close() }()
	buf := make([]byte, 32<<10)
	for {
		n, err := from.Read(buf)
		if err != nil {
			return
		}
		if c.frozen.Load() {
			continue
		}
		pieces.Add(1)
		if _, err := to.Write(buf[:n]); err != nil {
			return
		}
	}
}

// freeze stops passing on data of the connections that exist.
func (p *tcpProxy) freeze() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.connections {
		c.frozen.Store(true)
	}
}

// newProxiedClient returns a client that reaches a TLS server through a proxy.
// Its health checks are faster than usual, if it has them.
func newProxiedClient(t *testing.T, handler http.Handler, http2 bool, limit, ping, pong time.Duration) (*Client, *tcpProxy) {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	srv.EnableHTTP2 = http2
	srv.StartTLS()
	t.Cleanup(srv.Close)
	proxy := newTCPProxy(t, srv.Listener.Addr().String())

	rest, scaleSets := httpClients()
	for _, c := range []*http.Client{rest, scaleSets} {
		c.Timeout = limit
		transport := c.Transport.(*http.Transport).Clone()
		transport.TLSClientConfig.RootCAs = x509.NewCertPool()
		transport.TLSClientConfig.RootCAs.AddCert(srv.Certificate())
		if transport.HTTP2 != nil && transport.HTTP2.SendPingTimeout > 0 {
			transport.HTTP2.SendPingTimeout, transport.HTTP2.PingTimeout = ping, pong
		}
		t.Cleanup(transport.CloseIdleConnections)
		c.Transport = transport
	}
	c, err := newClient(testConfig(t, "https://"+proxy.Addr().String()), rest, scaleSets, metrics.New(), logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	return c, proxy
}

func TestDeadConnection(t *testing.T) {
	for _, protocol := range []struct {
		name  string
		http2 bool
		limit time.Duration
	}{
		// The ping has to notice this long before the limit does
		{"HTTP/2", true, 6 * time.Second},
		// There are no pings, but a request that reaches its limit closes its connection
		{"HTTP/1.1", false, 2 * time.Second},
	} {
		for _, api := range []struct {
			name string
			call func(ctx context.Context, c *Client) error
		}{
			{"scale sets", func(ctx context.Context, c *Client) error {
				_, err := c.RunnerExists(ctx, "r1")
				return err
			}},
			{"REST", func(ctx context.Context, c *Client) error {
				_, err := c.GetRunner(ctx, 42)
				return err
			}},
		} {
			t.Run(protocol.name+" "+api.name, func(t *testing.T) {
				t.Parallel()
				mux := newScaleSetMux()
				check := func(w http.ResponseWriter, r *http.Request, body string) {
					if got := r.ProtoMajor == 2; got != protocol.http2 {
						t.Errorf("Unexpected protocol: %s", r.Proto)
					}
					answer{status: http.StatusOK, body: body}.write(w)
				}
				mux.HandleFunc("GET /tenant/_apis/distributedtask/pools/0/agents", func(w http.ResponseWriter, r *http.Request) {
					check(w, r, `{"count":0,"value":[]}`)
				})
				mux.HandleFunc("GET /api/v3/orgs/o/actions/runners/42", func(w http.ResponseWriter, r *http.Request) {
					check(w, r, `{"id":42}`)
				})
				c, proxy := newProxiedClient(t, mux, protocol.http2, protocol.limit, 50*time.Millisecond, time.Second)

				// Each attempt has to fail or work by itself
				ctx := scaleset.WithRequestRetry(context.Background(), func(r *scaleset.RetryConfig) { r.Max = 0 })
				if err := api.call(ctx, c); err != nil {
					t.Fatal(err)
				}
				if got := proxy.accepted.Load(); got != 1 {
					t.Fatalf("Expected one connection, got %d", got)
				}
				proxy.freeze()

				failed := 0
				for failed < 5 {
					err := api.call(ctx, c)
					if err == nil {
						break
					}
					t.Log(err)
					failed++
				}
				if got := proxy.accepted.Load(); failed > 1 || got != 2 {
					t.Errorf("Expected at most one failed request and two connections, got %d and %d", failed, got)
				}
			})
		}
	}
}

// GitHub answers a request for messages only after a while if there are none.
// Until then, only the answers to pings show that the connection works.
func TestSilentConnectionIsKept(t *testing.T) {
	polls, release := make(chan struct{}, 5), make(chan struct{})
	mux := newScaleSetMux()
	mux.HandleFunc("POST /tenant/_apis/runtime/runnerscalesets/1/sessions", func(w http.ResponseWriter, r *http.Request) {
		answer{status: http.StatusOK, body: `{"sessionId":"6c1f2e9d-7b34-4f0b-8a57-5b0e3c1a92d4","messageQueueUrl":"` +
			serverURL(r) + `/tenant/messages","messageQueueAccessToken":"t","statistics":{}}`}.write(w)
	})
	mux.HandleFunc("GET /tenant/messages", func(w http.ResponseWriter, r *http.Request) {
		polls <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusAccepted)
	})
	c, proxy := newProxiedClient(t, mux, true, time.Minute, 20*time.Millisecond, 10*time.Second)

	session, err := scaleSetClient{c.scaleSets}.OpenSession(context.Background(), 1, "owner")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := session.GetMessage(context.Background(), 0, 1)
		done <- err
	}()
	<-polls

	// Each ping and each answer is a piece of data, and there is nothing else
	sent, received := proxy.sent.Load(), proxy.received.Load()
	eventually(t, "ten pings", func() bool {
		return proxy.sent.Load() >= sent+10 && proxy.received.Load() >= received+10
	})
	select {
	case err := <-done:
		t.Fatalf("Expected the request to go on, got %v", err)
	default:
	}
	close(release)
	if err := <-done; err != nil {
		t.Errorf("Expected no error, got %v", err)
	}
	if again, connections := len(polls), proxy.accepted.Load(); again != 0 || connections != 1 {
		t.Errorf("Expected one request on one connection, got %d more on %d", again, connections)
	}
}

func TestRESTRequestLimit(t *testing.T) {
	for _, tt := range []struct{ name, silent string }{
		{"token", "POST /api/v3/app/installations/2/access_tokens"},
		{"request", "GET /api/v3/orgs/o/actions/runners/42"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mux := newScaleSetMux()
			mux.HandleFunc(tt.silent, func(w http.ResponseWriter, r *http.Request) {
				// The server only notices that the client is gone after the body
				_, _ = io.Copy(io.Discard, r.Body)
				<-r.Context().Done()
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			rest, scaleSets := httpClients()
			// Without a limit, the test would never end
			if rest.Timeout == 0 {
				t.Fatal("Expected a limit")
			}
			rest.Timeout = 100 * time.Millisecond
			c, err := newClient(testConfig(t, srv.URL), rest, scaleSets, metrics.New(), logging.New("error"))
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			if _, err := c.GetRunner(context.Background(), 42); err == nil {
				t.Error("Expected an error")
			}
			if took := time.Since(start); took < rest.Timeout || took > 10*time.Second {
				t.Errorf("Expected an error after about %s, took %s", rest.Timeout, took)
			}
		})
	}
}

func TestHTTPClients(t *testing.T) {
	rest, scaleSets := httpClients()
	if rest.Timeout != time.Minute {
		t.Errorf("Expected a limit of 1 minute for the REST API, got %s", rest.Timeout)
	}
	if scaleSets.Timeout != scaleset.DefaultTimeout {
		t.Errorf("Expected the usual limit for scale sets, got %s", scaleSets.Timeout)
	}
	for name, c := range map[string]*http.Client{"REST": rest, "scale sets": scaleSets} {
		transport := c.Transport.(*http.Transport)
		if h := transport.HTTP2; h == nil || h.SendPingTimeout != 30*time.Second || h.PingTimeout != 10*time.Second {
			t.Errorf("%s: expected a ping after 30 seconds and 10 seconds for its answer, got %+v", name, h)
		}
		if transport.Proxy == nil || reflect.ValueOf(transport.Proxy).Pointer() != reflect.ValueOf(http.ProxyFromEnvironment).Pointer() {
			t.Errorf("%s: expected the proxy to come from the environment", name)
		}
	}
}
