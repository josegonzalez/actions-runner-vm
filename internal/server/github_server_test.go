package server

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

const (
	serverA = "" // github.com
	serverB = "https://github.example.com/api/v3"
)

// aRunner returns a runner that was last updated an hour ago, with an instance
// that has the same name.
func aRunner(name, state string) store.Runner {
	return store.Runner{
		ID: name, Name: name, PoolID: "p1", BackendType: "d1", State: state,
		InstanceID:     sql.NullString{String: name, Valid: true},
		GitHubRunnerID: sql.NullInt64{Int64: 7, Valid: true},
	}
}

// addRunners stores runners as if they were last updated an hour ago.
func addRunners(t *testing.T, s *store.Store, runners []store.Runner) {
	t.Helper()
	updated := time.Now().Add(-time.Hour)
	for _, r := range runners {
		r.CreatedAt = updated
		if err := s.CreateRunner(&r); err != nil {
			t.Fatal(err)
		}
		if err := s.UpdateRunner(&r); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB().Exec(`UPDATE runners SET updated_at = ? WHERE id = ?`, updated, r.ID); err != nil {
			t.Fatal(err)
		}
	}
}

// checkRunners checks that the database has exactly these runners in their state.
func checkRunners(t *testing.T, s *store.Store, want []store.Runner) {
	t.Helper()
	got, err := s.ListRunners("", "")
	if err != nil {
		t.Fatal(err)
	}
	states := make(map[string]string)
	for _, r := range got {
		states[r.ID] = r.State
	}
	if len(got) != len(want) {
		t.Errorf("Expected %d runners, got %v", len(want), states)
	}
	for _, r := range want {
		if states[r.ID] != r.State {
			t.Errorf("Expected runner %s to be %s, got %q", r.ID, r.State, states[r.ID])
		}
	}
}

func checkStoredServer(t *testing.T, s *store.Store, want string) {
	t.Helper()
	if got, _, err := s.GetSetting(store.SettingGitHubServer); err != nil || got != want {
		t.Errorf("Expected the stored server %q, got %q and %v", want, got, err)
	}
}

// checkingRunners stands in for the runner manager, and checks what is stored when
// it is started.
type checkingRunners struct {
	recordingRunners
	check func()
}

func (r checkingRunners) Start(ctx context.Context) error {
	r.check()
	return r.recordingRunners.Start(ctx)
}

// startAll runs a server until all its parts are started, or until it fails because
// of the port or the backends. The server must be saved before the runner manager
// starts.
func startAll(t *testing.T, srv *Server, fails, want string) {
	t.Helper()
	failure := errors.New("failure")
	rec := &recorder{listenerErr: failure} // The last part to start, so that Run ends
	if fails == "backends" {
		rec.initializeErr = failure
	}
	rec.use(srv)
	srv.runnerMgr = checkingRunners{recordingRunners{rec}, func() { checkStoredServer(t, srv.store, want) }}

	err := run(t, srv)
	if fails == "port" {
		if err == nil || !strings.Contains(err.Error(), "address already in use") {
			t.Errorf("Expected an error about the port, got %v", err)
		}
	} else if !errors.Is(err, failure) {
		t.Errorf("Expected %v, got %v", failure, err)
	}
	if started := rec.runnersStarted.Load() == 1; started != (fails == "") {
		t.Errorf("Expected the runner manager to be started: %v, got %v", fails == "", started)
	}
}

func TestNew_GitHubServerChange(t *testing.T) {
	valid, other := newTestServer(t, "127.0.0.1:0"), newTestServer(t, "127.0.0.1:0")
	valid.shutdown()
	other.shutdown()

	const changed = "github.api_url changed from github.com to github.example.com, but "
	const one = changed + "1 runner still belongs to github.com. Start arvm with the old address, run arvmctl pause --wait until it is gone, and run arvmctl resume after the change, see " + changingServerDocs
	const two = changed + "2 runners still belong to github.com. Start arvm with the old address, run arvmctl pause --wait until they are gone, and run arvmctl resume after the change, see " + changingServerDocs
	const back = "github.api_url changed from github.example.com to github.com, but 1 runner still belongs to github.example.com. " +
		"Start arvm with the old address, run arvmctl pause --wait until it is gone, and run arvmctl resume after the change, see " + changingServerDocs

	failedWithoutInstance := aRunner("r1", "failed")
	failedWithoutInstance.InstanceID = sql.NullString{}
	terminatingWithoutInstance := failedWithoutInstance
	terminatingWithoutInstance.State = "terminating" // Only its registration is left
	ended := func(state string) store.Runner {
		r := aRunner("r1", state)
		r.JobEndedAt = sql.NullTime{Time: time.Now(), Valid: true}
		return r
	}
	giteaRunner := aRunner("r1", "busy")
	giteaRunner.Provider = config.ProviderGitea

	const onlyGitea = "gitea"

	// start is a start with an address, or with no github section if that is onlyGitea. The runners are added after it.
	type start struct {
		api      string
		fails    string // Why the start fails after the check, if it does
		otherKey bool
		wantErr  string
		stored   string
		add      []store.Runner
	}
	add := func(runners ...store.Runner) start {
		return start{api: serverA, stored: "github.com", add: runners}
	}
	refused := func(wantErr string) start { return start{api: serverB, wantErr: wantErr, stored: "github.com"} }
	allowed := start{api: serverB, stored: "github.example.com"}

	inUse, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inUse.Close() })

	for _, tt := range []struct {
		name    string
		upgrade []store.Runner // In a database without the stored server
		starts  []start
	}{
		{name: "busy", starts: []start{add(aRunner("r1", "busy")), refused(one)}},
		{name: "idle", starts: []start{add(aRunner("r1", "idle")), refused(one)}},
		{name: "registering", starts: []start{add(aRunner("r1", "registering")), refused(one)}},
		{name: "terminating", starts: []start{add(aRunner("r1", "terminating")), refused(one)}},
		{name: "terminating after its job", starts: []start{add(ended("terminating")), allowed}},
		{name: "kept", starts: []start{add(ended("kept")), allowed}},
		{name: "kept and busy", starts: []start{add(ended("kept"), aRunner("r2", "busy")), refused(one)}},
		{name: "two runners", starts: []start{add(aRunner("r1", "busy"), aRunner("r2", "idle")), refused(two)}},
		{name: "changed back", starts: []start{add(aRunner("r1", "busy")), refused(one), add(), refused(one)}},
		{name: "no runners", starts: []start{add(), {api: serverB, stored: "github.example.com", add: []store.Runner{aRunner("r1", "busy")}},
			{api: serverA, wantErr: back, stored: "github.example.com"}}},
		{name: "other spelling", starts: []start{add(aRunner("r1", "busy")), {api: "https://api.github.com/", stored: "github.com"}}},
		{name: "after an upgrade", upgrade: []store.Runner{aRunner("r1", "busy")},
			starts: []start{allowed, {api: serverA, wantErr: back, stored: "github.example.com"}}},
		{name: "after an upgrade that fails", upgrade: []store.Runner{aRunner("r1", "busy")},
			starts: []start{{api: serverB, fails: "key"}, {api: serverB, fails: "port"}, {api: serverB, fails: "backends"}, add(), refused(one)}},
		{name: "no runners and a start that fails", starts: []start{add(),
			{api: serverB, fails: "key", stored: "github.com"}, {api: serverB, fails: "port", stored: "github.com"},
			{api: serverB, fails: "backends", stored: "github.com", add: []store.Runner{aRunner("r1", "busy")}}, refused(one), add()}},
		{name: "failed without an instance", starts: []start{add(failedWithoutInstance), allowed}},
		{name: "terminating without an instance", starts: []start{add(terminatingWithoutInstance), allowed}},
		{name: "failed with an instance", starts: []start{add(aRunner("r1", "failed")), refused(one)}},
		{name: "a runner of Gitea", starts: []start{add(giteaRunner), allowed}},
		{name: "only Gitea in between", starts: []start{add(aRunner("r1", "busy")), {api: onlyGitea, stored: "github.com"}, refused(one)}},
		{name: "only Gitea first", starts: []start{{api: onlyGitea}, add(aRunner("r1", "busy")), refused(one)}},
		{name: "other key", starts: []start{add(aRunner("r1", "busy")), {api: serverA, otherKey: true, stored: "github.com"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.db")
			withStore := func(f func(s *store.Store)) {
				t.Helper()
				s, err := store.New(path)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = s.Close() }()
				f(s)
			}
			runners, stored := tt.upgrade, ""
			withStore(func(s *store.Store) { addRunners(t, s, tt.upgrade) })

			for i, st := range tt.starts {
				cfg := *valid.cfg
				cfg.Database.Path, cfg.GitHub.APIURL = path, st.api
				if st.api == onlyGitea {
					cfg.GitHub = config.GitHubConfig{}
					cfg.Gitea = testGitea()
					cfg.Pools = []config.PoolConfig{{Name: "p1", Provider: config.ProviderGitea, Backend: "d1", Labels: []string{"linux"}, MaxRunners: 5, Ephemeral: true}}
				}
				if st.otherKey {
					cfg.GitHub.PrivateKey = other.cfg.GitHub.PrivateKey
				}
				switch st.fails {
				case "key":
					cfg.GitHub.PrivateKey = "invalid"
				case "port":
					cfg.API.Listen = inUse.Addr().String()
				}
				srv, err := New(&cfg, valid.log)
				if st.fails == "key" {
					if err == nil || !strings.Contains(err.Error(), "private key") {
						t.Fatalf("Start %d: expected an error about the key, got %v", i+1, err)
					}
				} else {
					got := ""
					if err != nil {
						got = err.Error()
					}
					if got != st.wantErr {
						t.Fatalf("Start %d: expected the error %q, got %q", i+1, st.wantErr, got)
					}
				}
				if err == nil {
					// New must not save it, since the start can still fail
					checkStoredServer(t, srv.store, stored)
					startAll(t, srv, st.fails, st.stored)
				}
				stored = st.stored

				withStore(func(s *store.Store) {
					checkRunners(t, s, runners)
					checkStoredServer(t, s, st.stored)
					addRunners(t, s, st.add)
				})
				runners = append(runners, st.add...)
			}
		})
	}
}

// The check comes after the lock, so another server gets the error about that. It
// comes before the rest of the configuration, which can have changed too.
func TestNew_GitHubServerChangeOrder(t *testing.T) {
	first := newTestServer(t, "127.0.0.1:0")
	addRunners(t, first.store, []store.Runner{aRunner("r1", "busy")})
	if err := saveGitHubServer(first.cfg.GitHub, first.store); err != nil {
		t.Fatal(err)
	}
	changed := *first.cfg
	changed.GitHub.APIURL = serverB
	changed.GitHub.PrivateKey = "invalid"
	changed.Backends = []config.BackendConfig{{Name: "d1", Type: "unknown"}}
	changed.Pools = append([]config.PoolConfig(nil), changed.Pools...)
	changed.Pools[0].Instance.UserData = filepath.Join(t.TempDir(), "missing.yaml")

	if _, err := New(&changed, first.log); !errors.Is(err, store.ErrLocked) {
		t.Errorf("Expected %v, got %v", store.ErrLocked, err)
	}
	first.shutdown()
	if _, err := New(&changed, first.log); err == nil || !strings.Contains(err.Error(), "github.api_url changed") {
		t.Errorf("Expected an error about the server, got %v", err)
	}
	// The error releases the database
	startAndStop(t, first.cfg, first)
}

func TestNew_InvalidAPIURL(t *testing.T) {
	valid := newTestServer(t, "127.0.0.1:0")
	valid.shutdown()
	for _, url := range []string{"github.example.com", "https://user:s3cret@", "https://user:s3cret@host:port"} {
		cfg := *valid.cfg
		cfg.GitHub.APIURL = url
		if _, err := New(&cfg, valid.log); err == nil || !strings.Contains(err.Error(), "github.api_url must be") || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("Expected an error about github.api_url without its value for %q, got %v", url, err)
		}
	}
}

func TestGitHubServer_StoreFails(t *testing.T) {
	s, err := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := checkGitHubServer(config.GitHubConfig{AppID: 1}, s); err == nil {
		t.Error("Expected an error from the check")
	}
	if err := saveGitHubServer(config.GitHubConfig{AppID: 1}, s); err == nil {
		t.Error("Expected an error from saving")
	}
}

// Without a github section, the runners in the database still belong to their server.
func TestGitHubServer_NotConfigured(t *testing.T) {
	s, err := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	addRunners(t, s, []store.Runner{aRunner("r1", "busy")})
	if err := saveGitHubServer(config.GitHubConfig{AppID: 1, APIURL: serverB}, s); err != nil {
		t.Fatal(err)
	}
	none := config.GitHubConfig{ScaleSetPrefix: "arvm"}
	if err := checkGitHubServer(none, s); err != nil {
		t.Error(err)
	}
	if err := saveGitHubServer(none, s); err != nil {
		t.Error(err)
	}
	checkStoredServer(t, s, "github.example.com")
}

func TestRun_CannotSaveGitHubServer(t *testing.T) {
	srv, rec := newTestServer(t, freePort(t)), &recorder{}
	rec.use(srv)
	if _, err := srv.store.DB().Exec(`CREATE TRIGGER refuse BEFORE INSERT ON settings BEGIN SELECT RAISE(FAIL, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	if err := run(t, srv); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("Expected the error of the database, got %v", err)
	}
	if rec.runnersStarted.Load()+rec.listenerStarted.Load() != 0 {
		t.Error("Expected neither the runner manager nor the listener to be started")
	}
	checkReleased(t, srv)
}
