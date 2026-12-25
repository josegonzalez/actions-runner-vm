package server

import (
	"database/sql"
	"errors"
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

func TestNew_GitHubServerChange(t *testing.T) {
	valid, other := newTestServer(t, "127.0.0.1:0"), newTestServer(t, "127.0.0.1:0")
	valid.shutdown()
	other.shutdown()

	const changed = "github.api_url changed from github.com to github.example.com, but "
	const one = changed + "1 runner still belongs to github.com. Start arvm with the old address and wait until it is gone, see " + changingServerDocs
	const two = changed + "2 runners still belong to github.com. Start arvm with the old address and wait until they are gone, see " + changingServerDocs
	const back = "github.api_url changed from github.example.com to github.com, but 1 runner still belongs to github.example.com. " +
		"Start arvm with the old address and wait until it is gone, see " + changingServerDocs

	failedWithoutInstance := aRunner("r1", "failed")
	failedWithoutInstance.InstanceID = sql.NullString{}
	giteaRunner := aRunner("r1", "busy")
	giteaRunner.Provider = config.ProviderGitea

	// start is a start with an address. The runners are added after it.
	type start struct {
		api      string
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

	for _, tt := range []struct {
		name    string
		upgrade []store.Runner // In a database without the stored server
		starts  []start
	}{
		{name: "busy", starts: []start{add(aRunner("r1", "busy")), refused(one)}},
		{name: "idle", starts: []start{add(aRunner("r1", "idle")), refused(one)}},
		{name: "registering", starts: []start{add(aRunner("r1", "registering")), refused(one)}},
		{name: "terminating", starts: []start{add(aRunner("r1", "terminating")), refused(one)}},
		{name: "two runners", starts: []start{add(aRunner("r1", "busy"), aRunner("r2", "idle")), refused(two)}},
		{name: "changed back", starts: []start{add(aRunner("r1", "busy")), refused(one), add(), refused(one)}},
		{name: "no runners", starts: []start{add(), {api: serverB, stored: "github.example.com", add: []store.Runner{aRunner("r1", "busy")}},
			{api: serverA, wantErr: back, stored: "github.example.com"}}},
		{name: "other spelling", starts: []start{add(aRunner("r1", "busy")), {api: "https://api.github.com/", stored: "github.com"}}},
		{name: "after an upgrade", upgrade: []store.Runner{aRunner("r1", "busy")},
			starts: []start{allowed, {api: serverA, wantErr: back, stored: "github.example.com"}}},
		{name: "failed without an instance", starts: []start{add(failedWithoutInstance), allowed}},
		{name: "failed with an instance", starts: []start{add(aRunner("r1", "failed")), refused(one)}},
		{name: "a runner of Gitea", starts: []start{add(giteaRunner), allowed}},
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
			runners := tt.upgrade
			withStore(func(s *store.Store) { addRunners(t, s, tt.upgrade) })

			for i, st := range tt.starts {
				cfg := *valid.cfg
				cfg.Database.Path, cfg.GitHub.APIURL = path, st.api
				if st.otherKey {
					cfg.GitHub.PrivateKey = other.cfg.GitHub.PrivateKey
				}
				srv, err := New(&cfg, valid.log)
				got := ""
				if err != nil {
					got = err.Error()
				} else if err := srv.store.Close(); err != nil {
					t.Fatal(err)
				}
				if got != st.wantErr {
					t.Fatalf("Start %d: expected the error %q, got %q", i+1, st.wantErr, got)
				}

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
	changed := *first.cfg
	changed.GitHub.APIURL = serverB
	changed.GitHub.PrivateKey = "invalid"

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

func TestCheckGitHubServer_StoreFails(t *testing.T) {
	s, err := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := checkGitHubServer(config.GitHubConfig{}, s); err == nil {
		t.Error("Expected an error")
	}
}

func TestCheckGitHubServer_CannotSave(t *testing.T) {
	s, err := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if _, err := s.DB().Exec(`CREATE TRIGGER refuse BEFORE INSERT ON settings BEGIN SELECT RAISE(FAIL, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	if err := checkGitHubServer(config.GitHubConfig{}, s); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("Expected the error of the database, got %v", err)
	}
}
