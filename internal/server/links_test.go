package server

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func addJobWithRun(t *testing.T, s *store.Store, runID int64) {
	t.Helper()
	if err := s.CreateJob(&store.Job{
		GitHubJobID: runID, GitHubRunID: sql.NullInt64{Int64: runID, Valid: true}, PoolID: "p1",
		Repository: sql.NullString{String: "me/app", Valid: true}, Status: "completed", QueuedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
}

// runURLsOf returns the addresses that the API of a server shows, by run ID.
func runURLsOf(t *testing.T, srv *Server) map[int64]string {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/jobs", nil)
	r.Host = "localhost"
	srv.apiServer.Handler().ServeHTTP(w, r)
	if strings.Contains(w.Body.String(), "s3cret") {
		t.Errorf("Expected no credentials, got %s", w.Body)
	}
	var jobs []struct {
		RunID  int64  `json:"github_run_id"`
		RunURL string `json:"run_url"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &jobs); err != nil {
		t.Fatalf("Failed to read %s: %v", w.Body, err)
	}
	urls := make(map[int64]string)
	for _, j := range jobs {
		urls[j.RunID] = j.RunURL
	}
	return urls
}

// Jobs only link to the server that they come from, also after a restart.
func TestRunURLs_ServerChange(t *testing.T) {
	valid := newTestServer(t, "127.0.0.1:0")
	valid.shutdown()
	cfg := *valid.cfg
	cfg.Database.Path = filepath.Join(t.TempDir(), "test.db")

	// A database from before arvm remembered the server
	s, err := store.New(cfg.Database.Path)
	if err != nil {
		t.Fatal(err)
	}
	addJobWithRun(t, s, 1)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	const (
		runs  = "/me/app/actions/runs/"
		com   = "https://github.com" + runs
		other = "https://github.example.com" + runs
	)
	for i, st := range []struct {
		api   string
		fails string
		want  map[int64]string
	}{
		{api: serverA, want: map[int64]string{1: com + "1"}},
		{api: serverA, want: map[int64]string{1: com + "1", 2: com + "2"}},
		// The old address must work after a start that fails
		{api: serverB, fails: "backends", want: map[int64]string{1: "", 2: "", 3: ""}},
		{api: "https://api.github.com/", want: map[int64]string{1: com + "1", 2: com + "2", 3: com + "3", 4: com + "4"}},
		{api: "https://user:s3cret@github.example.com/api/v3", want: map[int64]string{1: "", 2: "", 3: "", 4: "", 5: ""}},
		{api: serverB, want: map[int64]string{1: "", 2: "", 3: "", 4: "", 5: "", 6: other + "6"}},
		{api: serverA, want: map[int64]string{1: "", 2: "", 3: "", 4: "", 5: "", 6: "", 7: ""}},
		{api: serverA, want: map[int64]string{1: "", 2: "", 3: "", 4: "", 5: "", 6: "", 7: "", 8: com + "8"}},
	} {
		cfg.GitHub.APIURL = st.api
		srv, err := New(&cfg, valid.log)
		if err != nil {
			t.Fatalf("Start %d: %v", i+1, err)
		}
		if got := runURLsOf(t, srv); !reflect.DeepEqual(got, st.want) {
			t.Errorf("Start %d: expected %v, got %v", i+1, st.want, got)
		}
		stored := "github.com"
		if strings.Contains(st.api, "example") {
			stored = "github.example.com"
		}
		startAll(t, srv, st.fails, stored)

		if s, err = store.New(cfg.Database.Path); err != nil {
			t.Fatal(err)
		}
		addJobWithRun(t, s, int64(i+2))
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLastOldJob_Errors(t *testing.T) {
	s, err := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	if err := s.SetSetting(settingLastOldJob, "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := lastOldJob(config.GitHubConfig{}, s); err == nil {
		t.Error("Expected an error for an invalid value")
	}
	if err := s.SetSetting(store.SettingGitHubServer, "github.example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec("DROP TABLE jobs"); err != nil {
		t.Fatal(err)
	}
	if err := saveGitHubServer(config.GitHubConfig{AppID: 1}, s); err == nil {
		t.Error("Expected an error without the jobs")
	}
	checkStoredServer(t, s, "github.example.com")
}

// The old address and its links must still work after a change that could only be
// saved in part.
func TestRunURLs_ServerChangeCannotBeSaved(t *testing.T) {
	valid := newTestServer(t, "127.0.0.1:0")
	valid.shutdown()
	want := map[int64]string{1: "https://github.com/me/app/actions/runs/1"}
	for _, key := range []string{store.SettingGitHubServer, settingLastOldJob} {
		t.Run(key, func(t *testing.T) {
			cfg := *valid.cfg
			cfg.Database.Path = filepath.Join(t.TempDir(), "test.db")
			start := func(api string) *Server {
				t.Helper()
				cfg.GitHub.APIURL = api
				srv, err := New(&cfg, valid.log)
				if err != nil {
					t.Fatal(err)
				}
				return srv
			}

			srv := start(serverA)
			addJobWithRun(t, srv.store, 1)
			startAll(t, srv, "", "github.com")

			srv = start(serverB)
			for _, event := range []string{"INSERT", "UPDATE"} {
				if _, err := srv.store.DB().Exec(`CREATE TRIGGER refuse_` + event + ` BEFORE ` + event + ` ON settings
					WHEN NEW.key = '` + key + `' BEGIN SELECT RAISE(FAIL, 'refused'); END`); err != nil {
					t.Fatal(err)
				}
			}
			rec := &recorder{}
			rec.use(srv)
			if err := run(t, srv); err == nil || !strings.Contains(err.Error(), "refused") {
				t.Errorf("Expected the error of the database, got %v", err)
			}
			if rec.runnersStarted.Load() != 0 {
				t.Error("Expected the runner manager not to be started")
			}

			srv = start(serverA)
			defer srv.shutdown()
			checkStoredServer(t, srv.store, "github.com")
			if got := runURLsOf(t, srv); !reflect.DeepEqual(got, want) {
				t.Errorf("Expected %v, got %v", want, got)
			}
		})
	}
}

// Another GitHub server can give a job an ID that a job of the earlier one had.
func TestJobs_ServerChange(t *testing.T) {
	valid := newTestServer(t, "127.0.0.1:0")
	valid.shutdown()
	for _, completed := range []bool{true, false} {
		t.Run(fmt.Sprintf("old job completed=%v", completed), func(t *testing.T) {
			cfg := *valid.cfg
			cfg.Database.Path = filepath.Join(t.TempDir(), "test.db")
			// begin starts a server up to the point at which it starts its parts
			begin := func(api string) *Server {
				t.Helper()
				cfg.GitHub.APIURL = api
				srv, err := New(&cfg, valid.log)
				if err != nil {
					t.Fatal(err)
				}
				if err := saveGitHubServer(cfg.GitHub, srv.store); err != nil {
					t.Fatal(err)
				}
				return srv
			}
			jobs := func(srv *Server, want ...string) {
				t.Helper()
				list, err := srv.store.ListJobs(time.Now().Add(-time.Hour), "")
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, j := range list {
					got = append(got, j.JobName.String+" "+j.RunnerID.String+" "+j.Status)
				}
				slices.Sort(got)
				if !slices.Equal(got, want) {
					t.Errorf("Expected the jobs %q, got %q", want, got)
				}
			}
			runnerWithJob := func(srv *Server, id, job string) {
				t.Helper()
				if r, err := srv.store.GetRunner(id); err != nil {
					t.Fatal(err)
				} else if r == nil {
					r := &store.Runner{ID: id, Name: id, PoolID: "p1", State: "idle", CreatedAt: time.Now(), UpdatedAt: time.Now()}
					if err := srv.store.CreateRunner(r); err != nil {
						t.Fatal(err)
					}
				}
				if err := srv.runnerMgr.(*runner.Manager).JobStarted(types.JobEvent{RequestID: 7, RunnerName: id, JobName: job}); err != nil {
					t.Fatal(err)
				}
			}

			srv := begin(serverA)
			runnerWithJob(srv, "a", "old")
			// Without another server, nothing changes
			if err := srv.store.Close(); err != nil {
				t.Fatal(err)
			}
			srv = begin(serverA)
			runnerWithJob(srv, "a", "old")
			jobs(srv, "old a in_progress")

			status := "unknown"
			if completed {
				status = "completed"
				if _, err := srv.store.DB().Exec("UPDATE jobs SET status = 'completed', completed_at = CURRENT_TIMESTAMP"); err != nil {
					t.Fatal(err)
				}
			}
			// A failed runner whose instance is gone does not prevent the change
			if _, err := srv.store.DB().Exec("UPDATE runners SET state = 'failed'"); err != nil {
				t.Fatal(err)
			}
			if err := srv.store.Close(); err != nil {
				t.Fatal(err)
			}

			srv = begin(serverB)
			jobs(srv, "old a "+status)
			runnerWithJob(srv, "b", "new")
			jobs(srv, "new b in_progress", "old a "+status)
			if err := srv.store.Close(); err != nil {
				t.Fatal(err)
			}
			// The same message again, also after a restart
			srv = begin(serverB)
			defer func() { _ = srv.store.Close() }()
			runnerWithJob(srv, "b", "new")
			jobs(srv, "new b in_progress", "old a "+status)
		})
	}
}
