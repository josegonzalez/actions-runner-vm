package server

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// listedBackend only lists instances. Other methods, such as Delete, panic.
type listedBackend struct {
	types.Backend
	instances []types.ListedInstance
	err       error
	lists     int
	onList    func(lists int) // Runs after the list was made
}

func (b *listedBackend) List(context.Context) ([]types.ListedInstance, error) {
	b.lists++
	list := slices.Clone(b.instances)
	if b.onList != nil {
		b.onList(b.lists)
	}
	return list, b.err
}

func TestWarnLeftovers(t *testing.T) {
	const n1, n2 = "arvm-l-11111111", "arvm-l-22222222"
	const message = "Run arvm instance prune"
	instance := func(name, mark string) types.ListedInstance {
		return types.ListedInstance{ID: name, Name: name, Mark: mark, CreatedAt: time.Unix(1, 0)}
	}
	for _, tt := range []struct {
		name  string
		setUp func(t *testing.T, srv *Server, b *listedBackend, backends map[string]types.Backend)
		warns bool
		fails string // Backend with a warning about a failed search
		stops bool   // Whether the server stops during the first list
		lists int
	}{
		{name: "found", warns: true, lists: 2},
		{name: "gone at the second look", lists: 2, setUp: func(t *testing.T, srv *Server, b *listedBackend, _ map[string]types.Backend) {
			b.onList = func(int) { b.instances = nil }
		}},
		{name: "runner deleted after the list", lists: 1, setUp: func(t *testing.T, srv *Server, b *listedBackend, _ map[string]types.Backend) {
			if err := srv.store.CreateRunner(&store.Runner{ID: "r1", Name: n1, PoolID: "p1", BackendType: "d1", State: "idle"}); err != nil {
				t.Fatal(err)
			}
			b.onList = func(int) {
				b.instances = nil
				if err := srv.store.DeleteRunner("r1"); err != nil {
					t.Error(err)
				}
			}
		}},
		{name: "only backend fails", fails: "d1", lists: 1, setUp: func(t *testing.T, srv *Server, b *listedBackend, _ map[string]types.Backend) {
			b.instances, b.err = nil, errors.New("no answer")
		}},
		{name: "answer is not complete", warns: true, fails: "d1", lists: 2, setUp: func(t *testing.T, srv *Server, b *listedBackend, _ map[string]types.Backend) {
			b.err = errors.New("no answer")
		}},
		{name: "another backend fails", warns: true, fails: "other", lists: 2, setUp: func(t *testing.T, srv *Server, _ *listedBackend, backends map[string]types.Backend) {
			backends["other"] = &listedBackend{err: errors.New("no answer")}
		}},
		{name: "server stops", stops: true, lists: 1, setUp: func(t *testing.T, srv *Server, b *listedBackend, _ map[string]types.Backend) {
			b.err = errors.New("no answer")
		}},
		{name: "no ID", setUp: func(t *testing.T, srv *Server, _ *listedBackend, _ map[string]types.Backend) { srv.serverID = "" }},
		{name: "no search", setUp: func(t *testing.T, srv *Server, _ *listedBackend, _ map[string]types.Backend) {
			srv.leftoverBackends = nil
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := newTestServer(t, "")
			var log bytes.Buffer
			srv.log = logging.NewWithOutput("warn", &log)
			b := &listedBackend{instances: []types.ListedInstance{
				instance(n1, srv.serverID+"/"+n1), instance(n2, "bbbbbbbbbbbbbbbb/"+n2), instance("web", srv.serverID+"/"+n1),
			}}
			backends := map[string]types.Backend{"d1": b}
			srv.leftoverBackends = func() map[string]types.Backend { return backends }
			if tt.setUp != nil {
				tt.setUp(t, srv, b, backends)
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.stops {
				b.onList = func(int) { cancel() }
			}

			srv.warnLeftovers(ctx)
			if b.lists != tt.lists {
				t.Errorf("Expected %d lists, got %d", tt.lists, b.lists)
			}
			want := 0
			if tt.fails != "" {
				want++
				if strings.Count(log.String(), "Failed to look for leftover instances") != 1 ||
					!strings.Contains(log.String(), tt.fails) || !strings.Contains(log.String(), "no answer") {
					t.Errorf("Expected one warning about %s, got %s", tt.fails, log.String())
				}
			}
			if tt.warns {
				want++
				if !strings.Contains(log.String(), message) || !strings.Contains(log.String(), n1) ||
					strings.Contains(log.String(), n2) || strings.Contains(log.String(), "web") {
					t.Errorf("Expected a warning with only %s, got %s", n1, log.String())
				}
			}
			if lines := strings.Count(log.String(), "\n"); lines != want {
				t.Errorf("Expected %d warnings, got %s", want, log.String())
			}
		})
	}
}

func TestWarnLeftovers_DatabaseFails(t *testing.T) {
	srv := newTestServer(t, "")
	var log bytes.Buffer
	srv.log = logging.NewWithOutput("warn", &log)
	srv.leftoverBackends = func() map[string]types.Backend { return nil }
	if err := srv.store.Close(); err != nil {
		t.Fatal(err)
	}
	srv.warnLeftovers(t.Context())
	if strings.Count(log.String(), "\n") != 1 || !strings.Contains(log.String(), "database is closed") {
		t.Errorf("Expected one warning with the reason, got %s", log.String())
	}
}

// The server looks for leftovers when it runs, and not only in the tests above.
func TestRun_LooksForLeftovers(t *testing.T) {
	srv := newTestServer(t, "127.0.0.1:0")
	(&recorder{}).use(srv)
	called := make(chan struct{}, 1)
	srv.leftoverBackends = func() map[string]types.Backend {
		called <- struct{}{}
		return nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- srv.Run(ctx) }()
	select {
	case <-called:
	case err := <-result:
		t.Fatalf("Expected the server to run, got %v", err)
	case <-time.After(20 * time.Second):
		t.Error("Expected a search for leftovers")
	}
	cancel()
	select {
	case err := <-result:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Expected the server to stop")
	}
}

// New searches all backends that work, and no others.
func TestWorkingBackends(t *testing.T) {
	valid := newTestServer(t, "")
	valid.shutdown()
	srv, err := New(valid.cfg, valid.log)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.shutdown()
	if backends := srv.leftoverBackends(); len(backends) != 1 || backends["d1"] == nil {
		t.Errorf("Expected the backend d1, got %v", backends)
	}
	t.Setenv("PATH", t.TempDir()) // Without docker, the backend cannot be used
	if err := srv.backends.(*backend.Coordinator).Initialize(t.Context()); err == nil {
		t.Fatal("Expected no backend to work")
	}
	if backends := srv.leftoverBackends(); len(backends) != 0 {
		t.Errorf("Expected no backend, got %v", backends)
	}
}
