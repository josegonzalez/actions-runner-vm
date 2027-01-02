package server

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

func TestNew_SecondServer(t *testing.T) {
	first := newTestServer(t, "127.0.0.1:0")
	now := time.Now()
	if err := first.store.CreateRunner(&store.Runner{ID: "r1", Name: "r1", PoolID: "p1", BackendType: "d1", State: "provisioning", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}

	_, err := New(first.cfg, first.log)
	want := "another arvm server is already using " + first.cfg.Database.Path
	if !errors.Is(err, store.ErrLocked) || err.Error() != want {
		t.Errorf("Expected %q, got %v", want, err)
	}
	r, err := first.store.GetRunner("r1")
	if err != nil || r == nil || r.State != "provisioning" {
		t.Errorf("Expected the runner to be unchanged, got %+v and %v", r, err)
	}

	// Another database in the same directory
	other := *first.cfg
	other.Database.Path = filepath.Join(filepath.Dir(first.cfg.Database.Path), "other.db")
	startAndStop(t, &other, first)

	// The same database, after the first server has ended
	first.shutdown()
	startAndStop(t, first.cfg, first)
}

// startAndStop checks that a server can be created with cfg, and ends it.
func startAndStop(t *testing.T, cfg *config.Config, like *Server) {
	t.Helper()
	srv, err := New(cfg, like.log)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	srv.shutdown()
}

// The lock is only released when the store is closed, so this also shows that
// the database is closed.
func TestNew_FailureReleasesDatabase(t *testing.T) {
	valid := newTestServer(t, "127.0.0.1:0")
	valid.shutdown()

	for name, change := range map[string]func(cfg *config.Config){
		"user data": func(cfg *config.Config) {
			cfg.Pools = append([]config.PoolConfig(nil), cfg.Pools...)
			cfg.Pools[0].Instance.UserData = filepath.Join(t.TempDir(), "missing.yaml")
		},
		"backend":     func(cfg *config.Config) { cfg.Backends = []config.BackendConfig{{Name: "d1", Type: "unknown"}} },
		"private key": func(cfg *config.Config) { cfg.GitHub.PrivateKey = "invalid" },
		"base age": func(cfg *config.Config) {
			cfg.Backends = []config.BackendConfig{{Name: "d1", Type: "orbstack", Clone: config.CloneConfig{Enabled: true, BaseMaxAge: "invalid"}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := *valid.cfg
			change(&cfg)
			if _, err := New(&cfg, valid.log); err == nil || errors.Is(err, store.ErrLocked) {
				t.Errorf("Expected an error about the configuration, got %v", err)
			}
			startAndStop(t, valid.cfg, valid)
		})
	}
}

// recorder counts how often the parts of a server are started and stopped.
type recorder struct {
	initialized, maintained, runnersStarted, runnersStopped, listenerStarted, listenerStopped, movedRemoved atomic.Int32
	// disksRead counts the readings of free disk space before runners and listeners start
	disksRead atomic.Int32
	initializeErr, runnersErr, listenerErr                                                                  error
	// ctx is the context that the runner manager got
	ctx context.Context
}

type recordingBackends struct{ *recorder }

func (r recordingBackends) Initialize(ctx context.Context) error {
	r.initialized.Add(1)
	return r.initializeErr
}

func (r recordingBackends) Retry(context.Context, func(ctx context.Context, name string)) {}

func (r recordingBackends) Maintain(ctx context.Context) {
	r.maintained.Add(1)
	<-ctx.Done()
}

func (r recordingBackends) ReadDisks(context.Context) {
	if r.runnersStarted.Load() == 0 && r.listenerStarted.Load() == 0 {
		r.disksRead.Add(1)
	}
}

func (r recordingBackends) WatchDisks(ctx context.Context) { <-ctx.Done() }

type recordingRunners struct{ *recorder }

func (r recordingRunners) Start(ctx context.Context) error {
	r.runnersStarted.Add(1)
	r.ctx = ctx
	return r.runnersErr
}

// RemoveMoved must come after Start and before the listener.
func (r recordingRunners) RemoveMoved(context.Context) {
	if r.runnersStarted.Load() == 1 && r.listenerStarted.Load() == 0 {
		r.movedRemoved.Add(1)
	}
}

func (r recordingRunners) CleanUpBackend(context.Context, string) {}

// Stop waits like the runner manager does for runners that are being set up.
func (r recordingRunners) Stop() {
	r.runnersStopped.Add(1)
	if r.ctx != nil {
		<-r.ctx.Done()
	}
}

type recordingListener struct{ *recorder }

func (r recordingListener) Start(ctx context.Context) error {
	r.listenerStarted.Add(1)
	return r.listenerErr
}

func (r recordingListener) Stop() { r.listenerStopped.Add(1) }

func (r *recorder) use(srv *Server) {
	srv.backends, srv.runnerMgr, srv.listeners = recordingBackends{r}, recordingRunners{r}, []jobListener{recordingListener{r}}
}

// run calls Run and fails the test if it does not return in time.
func run(t *testing.T, srv *Server) error {
	t.Helper()
	result := make(chan error, 1)
	go func() { result <- srv.Run(context.Background()) }()
	select {
	case err := <-result:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("Expected Run to return")
		return nil
	}
}

// checkReleased checks that a server left neither its database nor its port in
// use.
func checkReleased(t *testing.T, srv *Server) {
	t.Helper()
	if err := srv.store.DB().Ping(); err == nil {
		t.Error("Expected the database to be closed")
	}
	startAndStop(t, srv.cfg, srv)
	l, err := net.Listen("tcp", srv.cfg.API.Listen)
	if err != nil {
		t.Fatalf("Expected the port to be closed, got %v", err)
	}
	l.Close()
}

// freePort returns an address that nothing listens on.
func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func TestRun_PortInUse(t *testing.T) {
	inUse, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer inUse.Close()
	srv, rec := newTestServer(t, inUse.Addr().String()), &recorder{}
	rec.use(srv)

	if err := run(t, srv); err == nil || !strings.Contains(err.Error(), "address already in use") {
		t.Errorf("Expected an error about the port, got %v", err)
	}
	if rec.initialized.Load()+rec.maintained.Load()+rec.runnersStarted.Load()+rec.listenerStarted.Load() != 0 {
		t.Error("Expected nothing to be started")
	}
	inUse.Close()
	checkReleased(t, srv)
}

func TestRun_StartFails(t *testing.T) {
	failure := errors.New("failure")
	for name, rec := range map[string]*recorder{
		"backends":       {initializeErr: failure},
		"runner manager": {runnersErr: failure},
		"listener":       {listenerErr: failure},
	} {
		t.Run(name, func(t *testing.T) {
			srv := newTestServer(t, freePort(t))
			rec.use(srv)
			if err := run(t, srv); !errors.Is(err, failure) {
				t.Errorf("Expected %v, got %v", failure, err)
			}
			if name == "listener" && rec.movedRemoved.Load() != 1 {
				t.Error("Expected the runners of moved pools to be removed before the listener starts")
			}
			if n := rec.disksRead.Load(); n != 1 {
				t.Errorf("Expected the free disk space to be read once before runners and listeners start, got %d", n)
			}
			checkReleased(t, srv)
		})
	}
}

// failingServer ends with an error soon after it starts to serve.
type failingServer struct {
	httpServer
	err error
}

func (s *failingServer) Serve(l net.Listener) error {
	l.Close()
	return s.err
}

func TestRun_APIFails(t *testing.T) {
	srv, rec := newTestServer(t, freePort(t)), &recorder{}
	rec.use(srv)
	failure := errors.New("failure")
	srv.apiServer = &failingServer{httpServer: srv.apiServer, err: failure}

	if err := run(t, srv); !errors.Is(err, failure) {
		t.Errorf("Expected %v, got %v", failure, err)
	}
	if rec.runnersStopped.Load() != 1 || rec.listenerStopped.Load() != 1 {
		t.Errorf("Expected the runner manager and the listener to be stopped once, got %d and %d", rec.runnersStopped.Load(), rec.listenerStopped.Load())
	}
	checkReleased(t, srv)
}
