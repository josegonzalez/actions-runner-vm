package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/github"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

const linkToRun42 = `<a href="https://github.com/me/app/actions/runs/42" rel="noreferrer">build</a>`

// setupLinks returns a server that links to github.com.
func setupLinks(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	srv, s := setupDashboard(t, "none")
	runURL, err := github.RunURLs(config.GitHubConfig{})
	if err != nil {
		t.Fatal(err)
	}
	srv.LinkRuns(runURL)
	return srv, s
}

// addJob stores a job with the number id. An empty provider means GitHub.
func addJob(t *testing.T, s *store.Store, provider string, id, runID int64, repository, name string) {
	t.Helper()
	if err := s.CreateJob(&store.Job{
		Provider: provider, GitHubJobID: id, GitHubRunID: sql.NullInt64{Int64: runID, Valid: runID != 0}, PoolID: "test-pool",
		Repository: nullString(repository), JobName: nullString(name), Status: "in_progress", QueuedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDashboard_JobLinks(t *testing.T) {
	for _, tt := range []struct {
		name, provider string
		runID          int64
		repository     string
		job            string
		want           string
	}{
		{"link", "", 42, "me/app", "build", linkToRun42},
		{"no run ID", "", 0, "me/app", "build", "build"},
		{"no owner and repository", "", 42, "/", "build", "build"},
		{"no owner", "", 42, "/app", "build", "build"},
		{"another provider", "gitea", 42, "me/app", "build", "build"},
		{"no name", "", 42, "me/app", "", `<a href="https://github.com/me/app/actions/runs/42" rel="noreferrer">7</a>`},
		{"HTML in the repository", "", 42, `me/app"><script>`, "build",
			`<a href="https://github.com/me/app%22%3E%3Cscript%3E/actions/runs/42" rel="noreferrer">build</a>`},
		{"HTML in the name", "", 42, "me/app", "</a><script>",
			`<a href="https://github.com/me/app/actions/runs/42" rel="noreferrer">&lt;/a&gt;&lt;script&gt;</a>`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv, s := setupLinks(t)
			addJob(t, s, tt.provider, 7, tt.runID, tt.repository, tt.job)
			w := visit(srv, http.MethodGet, "/jobs", "", "")
			checkStatus(t, w, http.StatusOK, "")
			checkBody(t, w, "<td>"+tt.want+"</td>")
			checkNoBody(t, w, "<script>")
		})
	}
}

func TestDashboard_RunnerJob(t *testing.T) {
	srv, s := setupLinks(t)
	const label = `<dt class="col-sm-3">Current job</dt><dd class="col-sm-9">`
	createRunner(t, s, "r1", "test-pool", "idle")
	check := func(want string) {
		t.Helper()
		w := visit(srv, http.MethodGet, "/runners/r1", "", "")
		checkStatus(t, w, http.StatusOK, "")
		checkBody(t, w, label+want+"</dd>")
	}

	// Another job without an ID must not count as the job of an idle runner
	addJob(t, s, "", 0, 41, "me/app", "other")
	check("")

	if _, err := s.DB().Exec("UPDATE runners SET state = 'busy', current_job_id = 7 WHERE id = 'r1'"); err != nil {
		t.Fatal(err)
	}
	check("7")
	addJob(t, s, "gitea", 7, 43, "me/other", "other")
	check("7")
	addJob(t, s, "", 7, 42, "me/app", "build")
	addJob(t, s, "gitea", 7, 43, "me/other", "other")
	check(linkToRun42)

	// The runner of another provider has the job of that one
	if _, err := s.DB().Exec("UPDATE runners SET provider = 'gitea'"); err != nil {
		t.Fatal(err)
	}
	check("other")
	if _, err := s.DB().Exec("UPDATE runners SET provider = 'github'"); err != nil {
		t.Fatal(err)
	}

	// Without a run ID, the name has no link
	if _, err := s.DB().Exec("UPDATE jobs SET github_run_id = NULL"); err != nil {
		t.Fatal(err)
	}
	check("build")

	if _, err := s.DB().Exec("DROP TABLE jobs"); err != nil {
		t.Fatal(err)
	}
	check("7")
}

func TestListJobs_RunURL(t *testing.T) {
	srv, s := setupLinks(t)
	addJob(t, s, "", 7, 42, "me/app", "build")
	addJob(t, s, "", 8, 0, "me/app", "build")

	var jobs []map[string]any
	w := visit(srv, http.MethodGet, "/api/v1/jobs", "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &jobs); err != nil || len(jobs) != 2 {
		t.Fatalf("Expected 2 jobs, got %s and %v", w.Body, err)
	}
	if got := jobs[1]["run_url"]; got != "https://github.com/me/app/actions/runs/42" {
		t.Errorf("Expected the address of run 42, got %v", got)
	}
	if got, found := jobs[0]["run_url"]; found {
		t.Errorf("Expected no address without a run ID, got %v", got)
	}

	// Without LinkRuns, no job has an address
	srv, s = setupDashboard(t, "none")
	addJob(t, s, "", 7, 42, "me/app", "build")
	if w := visit(srv, http.MethodGet, "/api/v1/jobs", "", ""); strings.Contains(w.Body.String(), "run_url") {
		t.Errorf("Expected no run_url, got %s", w.Body)
	}
}
